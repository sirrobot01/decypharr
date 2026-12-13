package request

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
)

func TestResponseHeaderTimeoutCanBeRaised(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	get := func(client *Client) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	short := New(WithTimeout(0), WithMaxRetries(0), WithResponseHeaderTimeout(50*time.Millisecond))
	if err := get(short); err == nil {
		t.Fatal("a server slower than the header timeout answered without error")
	}
	long := New(WithTimeout(0), WithMaxRetries(0), WithResponseHeaderTimeout(5*time.Second))
	if err := get(long); err != nil {
		t.Fatalf("a raised header timeout still failed: %v", err)
	}
}
