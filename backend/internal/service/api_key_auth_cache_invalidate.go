package service

import (
	"context"
	"errors"
)

// InvalidateAuthCacheByUserIDStrict leaves durable callers pending on lookup,
// shared deletion or publication failure. Every retry remains idempotent.
func (s *APIKeyService) InvalidateAuthCacheByUserIDStrict(ctx context.Context, userID int64) error {
	keys, err := s.apiKeyRepo.ListKeysByUserID(ctx, userID)
	if err != nil {
		return err
	}
	var failures []error
	for _, key := range keys {
		cacheKey := s.authCacheKey(key)
		s.invalidateLocalAuthCache(cacheKey)
		if s.cache != nil {
			failures = append(failures, s.cache.DeleteAuthCache(ctx, cacheKey))
			s.invalidateLocalAuthCache(cacheKey)
			failures = append(failures, s.cache.PublishAuthCacheInvalidation(ctx, cacheKey))
		}
	}
	return errors.Join(append(failures, ctx.Err())...)
}

// InvalidateAuthCacheByKey 清除指定 API Key 的认证缓存
func (s *APIKeyService) InvalidateAuthCacheByKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	cacheKey := s.authCacheKey(key)
	s.deleteAuthCache(ctx, cacheKey)
}

// InvalidateAuthCacheByUserID 清除用户相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByUserID(ctx context.Context, userID int64) {
	if userID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByUserID(ctx, userID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

// InvalidateAuthCacheByGroupID 清除分组相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByGroupID(ctx context.Context, groupID int64) {
	if groupID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByGroupID(ctx, groupID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

func (s *APIKeyService) deleteAuthCacheByKeys(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		s.deleteAuthCache(ctx, s.authCacheKey(key))
	}
}
