package export

import (
	"context"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

// listCache keeps, for one run, the lists several listers need, so each is
// fetched once: teams, users and service accounts are read by the listers of
// their own type, of query priority, and of service account tokens.
type listCache struct {
	teams    onceList[client.Team]
	users    onceList[client.User]
	accounts onceList[client.ServiceAccount]
}

type onceList[T any] struct {
	once  sync.Once
	items []T
	err   error
}

func (o *onceList[T]) get(fetch func() ([]T, error)) ([]T, error) {
	o.once.Do(func() { o.items, o.err = fetch() })
	return o.items, o.err
}

type listCacheKey struct{}

// withListCache returns ctx with a new list cache for one run.
func withListCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, listCacheKey{}, &listCache{})
}

func cacheOf(ctx context.Context) *listCache {
	if c, ok := ctx.Value(listCacheKey{}).(*listCache); ok {
		return c
	}
	return &listCache{}
}

func cachedTeams(ctx context.Context, c *client.Client) ([]client.Team, error) {
	return cacheOf(ctx).teams.get(func() ([]client.Team, error) { return c.ListTeams(ctx) })
}

func cachedUsers(ctx context.Context, c *client.Client) ([]client.User, error) {
	return cacheOf(ctx).users.get(func() ([]client.User, error) { return c.ListUsers(ctx) })
}

func cachedServiceAccounts(ctx context.Context, c *client.Client) ([]client.ServiceAccount, error) {
	return cacheOf(ctx).accounts.get(func() ([]client.ServiceAccount, error) { return c.ListServiceAccounts(ctx) })
}

// listConcurrency bounds the calls a lister makes at once for each item of
// a list (one per user for query priority, say).
const listConcurrency = 8

// forEach runs fn for every index below n, listConcurrency at a time, and
// returns the first error.
func forEach(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(listConcurrency)
	for i := 0; i < n; i++ {
		g.Go(func() error { return fn(gctx, i) })
	}
	return g.Wait()
}
