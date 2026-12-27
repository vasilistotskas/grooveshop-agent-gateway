package checkout

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A key's record is under a versioned family, scoped to the caller, the
// operation and, for a caller that did not sign, the checkout, and the platform's key is
// hashed: a record of another shape, written by a pod of another release, is
// under another key and never read.
func TestIdempotencyKeysAreVersionedAndScoped(t *testing.T) {
	const id = "6f1c2a52-3d8e-4c55-9a0f-0c6a2b9e1d11"
	const signer = "https://platform.example/ucp.json"
	ucp := Caller{Protocol: ProtocolUCP}
	key := hashed([]byte("k"))
	for want, c := range map[string]KeyedCall{
		"acp:create:" + key: {Caller: Caller{Protocol: ProtocolACP},
			Operation: OperationCreate},
		"acp:complete:" + id + ":" + key: {
			Caller:    Caller{Protocol: ProtocolACP},
			Operation: OperationComplete, Session: id},
		"ucp:complete:" + id + ":" + key: {Caller: ucp,
			Operation: OperationComplete, Session: id},
		"ucp:cancel:" + id + ":" + key: {Caller: ucp,
			Operation: OperationCancel, Session: id},
		"ucp@" + hashed([]byte(signer)) + ":cancel:" + key: {
			Caller:    Caller{Protocol: ProtocolUCP, Platform: signer},
			Operation: OperationCancel, Session: id},
	} {
		c.Schema, c.Key = "alpha", "k"
		assert.Equal(t, "ag:alpha:idem:v4:"+want, c.redisKey())
	}
}

// A call's mark names its key and its payload: another of either is another
// call.
func TestACallsMarkNamesItsKeyAndPayload(t *testing.T) {
	call := KeyedCall{Schema: "alpha", Key: "k", Fingerprint: "a"}
	otherKey, otherPayload := call, call
	otherKey.Key, otherPayload.Fingerprint = "l", "b"
	assert.NotEqual(t, call.Mark(), otherKey.Mark())
	assert.NotEqual(t, call.Mark(), otherPayload.Mark())
}

// Request equivalence is ACP's table (§6.2), plus what "semantic
// JSON equality of the request body" and §6.7 (extension fields "MUST
// participate in body comparison") imply.
func TestFingerprintFollowsTheSpecsEquivalence(t *testing.T) {
	cases := []struct {
		name       string
		a, b       string
		equivalent bool
	}{
		{"different key ordering",
			`{"a":1,"b":{"c":2,"d":[3]}}`, `{"b":{"d":[3],"c":2},"a":1}`,
			true},
		{"null value vs absent key",
			`{"a":1,"b":null}`, `{"a":1}`, false},
		{"trailing zeros in numbers", `{"q":1.0}`, `{"q":1}`, true},
		{"a number's spelling", `{"q":10.50}`, `{"q":1.05e1}`, true},
		{"array element ordering", `{"a":[1,2]}`, `{"a":[2,1]}`, false},
		{"an extension field", `{"a":1}`, `{"a":1,"ext":{"x":true}}`,
			false},
		{"whitespace", "{\n  \"a\" : [ 1 , 2 ]\n}", `{"a":[1,2]}`, true},
		// The first spells é as a JSON escape: backslash, u, 00e9.
		{"a string's escapes", "{\"s\":\"\x5cu00e9\"}", `{"s":"é"}`, true},
		{"another value", `{"a":1}`, `{"a":2}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Fingerprint([]byte(tc.a))
			require.NoError(t, err)
			b, err := Fingerprint([]byte(tc.b))
			require.NoError(t, err)
			assert.Equal(t, tc.equivalent, a == b)
		})
	}

	// ACP's cancel body is optional: none at all is not an empty object.
	none, err := Fingerprint(nil)
	require.NoError(t, err)
	empty, err := Fingerprint([]byte(`{}`))
	require.NoError(t, err)
	assert.NotEqual(t, none, empty)
}
