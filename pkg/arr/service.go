package arr

import (
	"cmp"
	"context"
	"crypto/subtle"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"golang.org/x/sync/singleflight"
)

// Service owns every configured Arr instance and every call made to one.
type Service struct {
	mu   sync.RWMutex
	arrs map[string]Arr

	client   *request.Client
	mutation *request.Client
	// slowReads is for reads the arr takes minutes to answer, such as listing a
	// download's files for manual import.
	slowReads *request.Client
	logger    zerolog.Logger
	cleanups  singleflight.Group

	// importsMu guards imports: per arr, the downloads queue cleanup has
	// already sent a manual import for.
	importsMu sync.Mutex
	imports   map[string]map[string]struct{}
}

// slowReadTimeout is how long a slow read may wait for the arr to start
// answering.
const slowReadTimeout = 10 * time.Minute

func New() *Service {
	service := &Service{
		arrs:   make(map[string]Arr),
		logger: logger.New("arr"),
		client: request.New(
			request.WithTimeout(0),
			request.WithMaxRetries(5),
		),
		// Mutations are not retried: a repeated blocklist or search is a second
		// user-visible action, not a second read.
		mutation: request.New(
			request.WithTimeout(0),
			request.WithMaxRetries(0),
		),
		// Sonarr inspects every file in a download before it answers a
		// manualimport lookup, which takes minutes for a large pack on a busy
		// server. Retrying a lookup that timed out only starts that work again.
		slowReads: request.New(
			request.WithTimeout(0),
			request.WithMaxRetries(1),
			request.WithResponseHeaderTimeout(slowReadTimeout),
		),
	}
	for _, configured := range config.Get().Arrs {
		instance := fromConfig(configured)
		if !instance.Reachable() || utils.ValidateURL(instance.Host) != nil {
			continue
		}
		service.arrs[instance.Name] = instance
	}
	return service
}

func (s *Service) Get(name string) (Arr, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	instance, ok := s.arrs[name]
	return instance, ok
}

// MatchCredentials checks saved Arr credentials without a network request.
// An empty category permits login before the client sends its category.
func (s *Service) MatchCredentials(category, host, token string) (Arr, bool) {
	if host == "" || token == "" {
		return Arr{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for name, instance := range s.arrs {
		if category != "" && name != category {
			continue
		}
		if host != instance.Host || subtle.ConstantTimeCompare([]byte(token), []byte(instance.Token)) != 1 {
			continue
		}
		if instance.Source != SourceAuto {
			return instance, true
		}
		// Auto-discovered credentials must also exist in the saved config.
		for _, configured := range config.Get().Arrs {
			if configured.Name == name && configured.Host == host &&
				subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimSpace(configured.Token))) == 1 {
				return instance, true
			}
		}
	}
	return Arr{}, false
}

// GetOrCreate returns a placeholder for a category with no configured Arr, so
// a download can still be categorised.
func (s *Service) GetOrCreate(name string) Arr {
	if name == "" {
		name = "uncategorized"
	}
	if instance, ok := s.Get(name); ok {
		return instance
	}
	return Arr{Name: name, Type: inferType("", name), Source: SourceManual}
}

func (s *Service) All() []Arr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	instances := slices.Collect(maps.Values(s.arrs))
	slices.SortFunc(instances, func(left, right Arr) int {
		return cmp.Compare(left.Name, right.Name)
	})
	return instances
}

func (s *Service) AddOrUpdate(instance Arr) {
	if !instance.Reachable() || utils.ValidateURL(instance.Host) != nil {
		return
	}
	if instance.Type == "" {
		instance.Type = inferType(instance.Host, instance.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arrs[instance.Name] = instance
}

func (s *Service) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.arrs)
}

func (s *Service) SyncFromConfig(configured []config.Arr) {
	updated := make(map[string]Arr, len(configured))
	for _, c := range configured {
		updated[c.Name] = fromConfig(c)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for name, current := range s.arrs {
		instance, ok := updated[name]
		if !ok {
			updated[name] = current
			continue
		}
		// Keep the resolved host only when the configured one is unusable.
		if utils.ValidateURL(instance.Host) != nil {
			instance.Host = current.Host
		}
		instance.Token = cmp.Or(instance.Token, current.Token)
		updated[name] = instance
	}
	s.arrs = updated
}

func (s *Service) SyncToConfig() []config.Arr {
	merged := make(map[string]config.Arr)
	for _, c := range config.Get().Arrs {
		if c.Host == "" || c.Token == "" {
			continue
		}
		merged[c.Name] = c
	}

	for _, instance := range s.All() {
		existing, ok := merged[instance.Name]
		if !ok {
			merged[instance.Name] = instance.toConfig()
			continue
		}
		if utils.ValidateURL(instance.Host) == nil {
			existing.Host = instance.Host
		}
		existing.Token = cmp.Or(existing.Token, instance.Token)
		existing.SkipRepair = instance.SkipRepair
		existing.DownloadUncached = instance.DownloadUncached
		existing.SelectedDebrid = instance.SelectedDebrid
		merged[instance.Name] = existing
	}
	return slices.Collect(maps.Values(merged))
}

// ResolveType records the application an instance reported, so a name that
// does not say "sonarr" or "radarr" is still classified correctly.
func (s *Service) ResolveType(ctx context.Context, name string) Type {
	instance, ok := s.Get(name)
	if !ok {
		return Others
	}
	if instance.Type == Sonarr || instance.Type == Radarr {
		return instance.Type
	}
	kind, err := s.Probe(ctx, instance)
	if err != nil {
		s.logger.Debug().Err(err).Str("arr", name).Msg("Could not detect arr type")
		return instance.Type
	}
	if kind == Others {
		return instance.Type
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.arrs[name]; ok {
		current.Type = kind
		s.arrs[name] = current
	}
	return kind
}

// CleanupQueues runs the configured queue cleanup rules against every
// instance, one run per instance at a time.
func (s *Service) CleanupQueues(ctx context.Context) {
	var wg sync.WaitGroup
	for _, instance := range s.All() {
		// Prowlarr manages indexers and has no download queue.
		if instance.Type == Prowlarr {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = s.cleanups.Do(instance.Name, func() (any, error) {
				if err := s.CleanupQueue(ctx, instance.Name); err != nil {
					s.logger.Error().Err(err).Str("arr", instance.Name).Msg("Failed to clean up arr queue")
				}
				return nil, nil
			})
		}()
	}
	wg.Wait()
}

func (s *Service) instance(name string) (Arr, error) {
	instance, ok := s.Get(name)
	if !ok || !instance.Reachable() {
		return Arr{}, fmt.Errorf("%w: %q", ErrNotConfigured, name)
	}
	return instance, nil
}

func (s *Service) instanceOfType(name string, want Type) (Arr, error) {
	instance, err := s.instance(name)
	if err != nil {
		return Arr{}, err
	}
	if instance.Type != want {
		return Arr{}, fmt.Errorf("%w: arr %q is %s, want %s", ErrUnsupportedType, name, instance.Type, want)
	}
	return instance, nil
}
