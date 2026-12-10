package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/golang-jwt/jwt/v5"
)

const (
	keyRefreshCooldown = 5 * time.Second
	maxJWKSetBytes     = 2 << 20
)

type remoteSigningKeys struct {
	ctx      context.Context
	timeout  time.Duration
	ttl      time.Duration
	name     string
	endpoint func(context.Context, *http.Client) (string, error)
	client   *http.Client

	mu          sync.Mutex
	keys        jwt.Keyfunc
	refreshAt   time.Time
	nextAttempt time.Time
	refreshing  chan struct{}
}

func newRemoteSigningKeys(ctx context.Context, cfg config.AuthConfig, name string, endpoint func(context.Context, *http.Client) (string, error)) *remoteSigningKeys {
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ttl := cfg.OIDCJWKSRefreshTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &remoteSigningKeys{
		ctx: ctx, timeout: timeout, ttl: ttl, name: name, endpoint: endpoint,
		client: &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many key server redirects")
			}
			if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("key server redirect downgraded HTTPS")
			}
			return nil
		}},
	}
}

func remoteKeyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("expected an absolute HTTP or HTTPS key server URL")
	}
	return u, nil
}

func (s *remoteSigningKeys) keyfunc(ctx context.Context) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) { return s.lookup(ctx, token) }
}

func (s *remoteSigningKeys) lookup(ctx context.Context, token *jwt.Token) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	key, err := lookupSigningKey(s.keys, token)
	now := time.Now()
	if (err != nil || !now.Before(s.refreshAt)) && s.refreshing == nil && !now.Before(s.nextAttempt) {
		s.refreshing = make(chan struct{})
		s.nextAttempt = now.Add(keyRefreshCooldown)
		go s.refresh(s.refreshing)
	}
	refreshing := s.refreshing
	s.mu.Unlock()
	// An existing key can verify the token while issuer discovery or a JWKS refresh is in flight.
	if err == nil || refreshing == nil {
		return key, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-refreshing:
		s.mu.Lock()
		keys := s.keys
		s.mu.Unlock()
		return lookupSigningKey(keys, token)
	}
}

func lookupSigningKey(keys jwt.Keyfunc, token *jwt.Token) (any, error) {
	if keys == nil {
		return nil, errors.New("no remote signing keys loaded")
	}
	return keys(token)
}

func (s *remoteSigningKeys) refresh(done chan struct{}) {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	keys, err := s.load(ctx)
	result := "success"
	if err != nil {
		result = "failure"
	}
	observability.Global().RecordDependencyEvent(ctx, "auth", s.name, result)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.keys = keys
		s.refreshAt = time.Now().Add(s.ttl)
	} else {
		s.nextAttempt = time.Now().Add(keyRefreshCooldown)
	}
	s.refreshing = nil
	close(done)
}

func (s *remoteSigningKeys) load(ctx context.Context) (jwt.Keyfunc, error) {
	endpoint, err := s.endpoint(ctx, s.client)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signing key endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxJWKSetBytes {
		return nil, errors.New("remote JWK Set exceeds size limit")
	}
	var document struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &document); err != nil || document.Keys == nil {
		return nil, errors.New("remote JWK Set is missing its keys array")
	}
	keys, err := keyfunc.NewJWKSetJSON(body)
	if err != nil {
		return nil, err
	}
	return keys.Keyfunc, nil
}
