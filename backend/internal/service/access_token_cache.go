package service

import (
	"context"
	"time"
)

// AccessTokenCache stores short-lived access tokens and coordinates refresh across providers.
type AccessTokenCache interface {
	// GetAccessToken returns an empty token and nil error on a cache miss.
	// cacheKey identifies the provider and credential scope.
	GetAccessToken(ctx context.Context, cacheKey string) (string, error)
	SetAccessToken(ctx context.Context, cacheKey string, token string, ttl time.Duration) error
	DeleteAccessToken(ctx context.Context, cacheKey string) error

	AcquireRefreshLock(ctx context.Context, cacheKey string, ttl time.Duration) (bool, error)
	ReleaseRefreshLock(ctx context.Context, cacheKey string) error
}
