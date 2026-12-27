package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
)

func TestLoadRejectsMalformedConversationID(t *testing.T) {
	s := NewStore(nil, room.New(nil, testRoom, nil), 0, 10)
	_, err := s.Load(t.Context(), "demostore", "../evil", "203.0.113.7")
	assert.ErrorIs(t, err, ErrInvalidConversation,
		"client input, answered 400 rather than 503")
}

func TestLoadEmptyIDStartsFresh(t *testing.T) {
	s := NewStore(nil, room.New(nil, testRoom, nil), 0, 10)
	c, err := s.Load(t.Context(), "demostore", "", "203.0.113.7")
	require.NoError(t, err)
	assert.NotEmpty(t, c.ID)
	assert.Empty(t, c.Turns)
}
