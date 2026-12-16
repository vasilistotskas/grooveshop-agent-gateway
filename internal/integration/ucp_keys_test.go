//go:build integration

package integration

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/config"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// sealedKeyName is the record a store's signing key is held in.
func sealedKeyName(schema string) string {
	return "ag:" + schema + ":ucp:signing_key:es256:aes256gcm"
}

// testKEK is a fresh key-encryption key.
func testKEK(t *testing.T) []byte {
	t.Helper()
	kek := make([]byte, 32)
	_, err := rand.Read(kek)
	require.NoError(t, err)
	return kek
}

// newKeys is the store of signing keys sealed under kek.
func newKeys(t *testing.T, rdb *redis.Client, kek []byte) *ucp.Keys {
	t.Helper()
	keys, err := ucp.NewKeys(rdb, kek)
	require.NoError(t, err)
	return keys
}

func TestSigningKeysDistinctPerSchema(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	kek := testKEK(t)
	keys := newKeys(t, rdb, kek)

	alpha, err := keys.ForSchema(ctx, "alpha")
	require.NoError(t, err)
	beta, err := keys.ForSchema(ctx, "beta")
	require.NoError(t, err)
	assert.NotEqual(t, alpha.KID, beta.KID,
		"schemas must not share a signing identity")

	// A fresh instance (another pod) loads the same persisted keys.
	again, err := newKeys(t, rdb, kek).ForSchema(ctx, "alpha")
	require.NoError(t, err)
	assert.Equal(t, alpha.KID, again.KID)
	assert.Equal(t, alpha.JWK(), again.JWK())
}

// Redis holds a store's key sealed, and only there: the record carries
// neither the scalar nor its base64, never expires, and is the only one a
// mint writes.
func TestSigningKeyIsSealedInRedis(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	key, err := newKeys(t, rdb, testKEK(t)).ForSchema(ctx, "alpha")
	require.NoError(t, err)

	scalar, err := key.Private.Bytes()
	require.NoError(t, err)
	stored, err := rdb.Get(ctx, sealedKeyName("alpha")).Result()
	require.NoError(t, err)
	assert.NotContains(t, stored, base64.StdEncoding.EncodeToString(scalar))
	raw, err := base64.StdEncoding.DecodeString(stored)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), string(scalar))

	ttl, err := rdb.PTTL(ctx, sealedKeyName("alpha")).Result()
	require.NoError(t, err)
	assert.Equal(t, time.Duration(-1), ttl, "the key never expires")
	names, err := rdb.Keys(ctx, "*").Result()
	require.NoError(t, err)
	assert.Equal(t, []string{sealedKeyName("alpha")}, names)
}

// A sealed key opens only where it was sealed. Another key-encryption
// key, or the record copied to another store, is an error: never a key
// minted over it, which would rotate the store's published key.
func TestSealedSigningKeyIsNeverReplaced(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	kek := testKEK(t)
	alpha, err := newKeys(t, rdb, kek).ForSchema(ctx, "alpha")
	require.NoError(t, err)
	sealed, err := rdb.Get(ctx, sealedKeyName("alpha")).Result()
	require.NoError(t, err)

	_, err = newKeys(t, rdb, testKEK(t)).ForSchema(ctx, "alpha")
	require.Error(t, err, "another key-encryption key must not open it")

	require.NoError(t, rdb.Set(ctx, sealedKeyName("beta"), sealed, 0).Err())
	_, err = newKeys(t, rdb, kek).ForSchema(ctx, "beta")
	require.Error(t, err, "a record moved to another store must not open")

	after, err := rdb.Get(ctx, sealedKeyName("alpha")).Result()
	require.NoError(t, err)
	assert.Equal(t, sealed, after)
	again, err := newKeys(t, rdb, kek).ForSchema(ctx, "alpha")
	require.NoError(t, err)
	assert.Equal(t, alpha.KID, again.KID)
}

// No schema adopts a pre-existing platform-wide key. The gateway once
// seeded tenant #1 from a global ag:ucp:signing_key left over from
// before keys went per-schema; that adoption is gone, so a stray global
// key is inert and every schema mints its own identity.
func TestNoSchemaAdoptsAGlobalKey(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	require.NoError(t,
		rdb.Set(ctx, "ag:ucp:signing_key", "stale-global-seed", 0).Err())

	key, err := newKeys(t, rdb, testKEK(t)).ForSchema(ctx, "alpha")
	require.NoError(t, err)

	seed, err := rdb.Get(ctx, sealedKeyName("alpha")).Result()
	require.NoError(t, err)
	assert.NotEqual(t, "stale-global-seed", seed,
		"a leftover global key must never become a schema's identity")
	assert.NotEmpty(t, key.KID)
}

// Pods that need a store's first key at the same time agree on one: the
// first mint is kept and every other pod reads it.
func TestConcurrentFirstUseMintsOneKey(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	kek := testKEK(t)
	const pods = 16
	kids := make([]string, pods)
	errs := make([]error, pods)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range pods {
		keys := newKeys(t, rdb, kek)
		wg.Go(func() {
			<-start
			key, err := keys.ForSchema(ctx, "alpha")
			if err != nil {
				errs[i] = err
				return
			}
			kids[i] = key.KID
		})
	}
	close(start)
	wg.Wait()
	stored, err := newKeys(t, rdb, kek).ForSchema(ctx, "alpha")
	require.NoError(t, err)
	for i := range pods {
		require.NoError(t, errs[i])
		assert.Equal(t, stored.KID, kids[i], "pod %d", i)
	}
}

func TestProfilePublishesOnlyOwnKey(t *testing.T) {
	rdb := startRedis(t)
	ctx := t.Context()
	keys := newKeys(t, rdb, testKEK(t))

	alpha, err := keys.ForSchema(ctx, "alpha")
	require.NoError(t, err)
	beta, err := keys.ForSchema(ctx, "beta")
	require.NoError(t, err)

	serve := func(schema string) []map[string]string {
		tn := &tenant.Tenant{
			SchemaName:      schema,
			DefaultLocale:   "el",
			DefaultCurrency: "EUR",
			Domain:          schema + ".example.test",
		}
		req := httptest.NewRequest(http.MethodGet, "/.well-known/ucp", nil)
		req = req.WithContext(tenant.NewContext(req.Context(), tn))
		rec := httptest.NewRecorder()
		ucp.ProfileHandler(keys, config.HandlerEnvSandbox, quietLogger()).
			ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var profile struct {
			Keys []map[string]string `json:"keys"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &profile))
		return profile.Keys
	}

	alphaKeys := serve("alpha")
	require.Len(t, alphaKeys, 1)
	assert.Equal(t, alpha.KID, alphaKeys[0]["kid"])

	betaKeys := serve("beta")
	require.Len(t, betaKeys, 1)
	assert.Equal(t, beta.KID, betaKeys[0]["kid"])
	assert.NotEqual(t, alphaKeys[0]["kid"], betaKeys[0]["kid"])
}
