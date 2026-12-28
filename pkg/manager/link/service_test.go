package link

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// mintingClient counts how many download links the service asks for.
type mintingClient struct {
	debrid.Client
	url     string
	minted  atomic.Int64
	deleted atomic.Int64
}

func (c *mintingClient) GetDownloadLink(context.Context, string, *types.File) (types.DownloadLink, error) {
	c.minted.Add(1)
	return types.DownloadLink{Debrid: "provider", Filename: "file.mkv", Link: "file", DownloadLink: c.url}, nil
}

func (c *mintingClient) DeleteLink(types.DownloadLink) error {
	c.deleted.Add(1)
	return nil
}

func linkEntry() *storage.Entry {
	return &storage.Entry{
		InfoHash:       "hash",
		ActiveProvider: "provider",
		Files:          map[string]*storage.File{"file.mkv": {Name: "file.mkv"}},
		Providers: map[string]*storage.ProviderEntry{
			"provider": {ID: "1", Files: map[string]*storage.ProviderFile{"file.mkv": {Id: "1", Link: "file"}}},
		},
	}
}

func TestThrottledValidationKeepsTheLink(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadGateway, 520} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var healthy atomic.Bool
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if healthy.Load() {
					return
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			t.Cleanup(cdn.Close)

			client := &mintingClient{url: cdn.URL}
			clients := xsync.NewMap[string, debrid.Client]()
			clients.Store("provider", client)
			service := New(clients, nil, nil, nil, cdn.Client(), 0, zerolog.Nop())

			_, err := service.GetLink(t.Context(), linkEntry(), "file.mkv")
			linkErr := GetLinkError(err)
			if linkErr == nil {
				t.Fatalf("GetLink() error = %v, want a link error", err)
			}
			if status == http.StatusTooManyRequests && linkErr.RetryAfter != time.Minute {
				t.Fatalf("RetryAfter = %s", linkErr.RetryAfter)
			}
			if client.minted.Load() != 1 || client.deleted.Load() != 0 {
				t.Fatalf("minted %d and deleted %d links, want 1 and 0", client.minted.Load(), client.deleted.Load())
			}

			// The failure is not memoised, so the link works once the CDN does.
			healthy.Store(true)
			if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err != nil {
				t.Fatalf("GetLink() after recovery error = %v", err)
			}
		})
	}
}

// refusingCDN answers with status until healthy is set.
func refusingCDN(t *testing.T, status int) (cdn *httptest.Server, healthy *atomic.Bool) {
	healthy = &atomic.Bool{}
	cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(cdn.Close)
	return cdn, healthy
}

func TestRefusedLinkIsNotRememberedOrReplacedEveryTime(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			cdn, healthy := refusingCDN(t, status)
			client := &mintingClient{url: cdn.URL}
			clients := xsync.NewMap[string, debrid.Client]()
			clients.Store("provider", client)
			service := New(clients, nil, nil, nil, cdn.Client(), 0, zerolog.Nop())

			for range 20 {
				_, err := service.GetLink(t.Context(), linkEntry(), "file.mkv")
				if linkErr := GetLinkError(err); linkErr == nil || !linkErr.IsPermanent() {
					t.Fatalf("GetLink() error = %v, want a permanent link error", err)
				}
			}
			if deleted := client.deleted.Load(); deleted != 1 {
				t.Errorf("replaced the link %d times in 20 reads, want 1", deleted)
			}

			// The CDN serves the file again: so does the next read.
			healthy.Store(true)
			if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err != nil {
				t.Fatalf("GetLink() after recovery error = %v", err)
			}
		})
	}
}

func TestRefusedLinkIsReplacedInTheSameRead(t *testing.T) {
	refused, _ := refusingCDN(t, http.StatusUnauthorized)
	fresh, healthy := refusingCDN(t, http.StatusUnauthorized)
	healthy.Store(true)

	client := &replacingClient{mintingClient: mintingClient{url: refused.URL}, next: fresh.URL}
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("provider", client)
	service := New(clients, nil, nil, nil, fresh.Client(), 0, zerolog.Nop())

	link, err := service.GetLink(t.Context(), linkEntry(), "file.mkv")
	if err != nil || link.DownloadLink != fresh.URL {
		t.Fatalf("GetLink() = %q, %v, want the new link", link.DownloadLink, err)
	}
}

// replacingClient hands out next once its link has been deleted.
type replacingClient struct {
	mintingClient
	next string
}

func (c *replacingClient) DeleteLink(link types.DownloadLink) error {
	c.url = c.next
	return c.mintingClient.DeleteLink(link)
}
