package room

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// A value is counted for its caller over all stores, its store and its pool;
// one without an account for none.
func TestAnAccountsKeys(t *testing.T) {
	assert.Nil(t, Account{}.Keys("alpha"))
	assert.Equal(t, []string{
		"ag:room:chat:203.0.113.7", "ag:alpha:room:chat", "ag:room:chat",
	}, Account{Pool: Chat, Caller: "203.0.113.7"}.Keys("alpha"))
}

// Every pool's refusals are exported before the first one.
func TestEveryPoolsRefusalsStartAtZero(t *testing.T) {
	metrics := obs.NewMetrics()

	New(nil, 1, metrics)

	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	refusals := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "gateway_room_refusals_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			refusals[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
		}
	}
	assert.Equal(t, map[string]float64{
		"guests": 0, "customers": 0, "chat": 0, "answers": 0,
	}, refusals)
}
