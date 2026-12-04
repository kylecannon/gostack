package sts

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func Test_sessions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	live := session{userID: "u", account: "000000000000", arn: "a", expires: now.Add(time.Hour)}

	t.Run("a live session is found", func(t *testing.T) {
		s := newSessions()
		s.put("k", live, now)

		got, ok := s.get("k", now)

		assert.True(t, ok)
		assert.Equal(t, live, got)
	})

	t.Run("an expired session is not", func(t *testing.T) {
		s := newSessions()
		s.put("k", live, now)

		_, ok := s.get("k", now.Add(time.Hour))

		assert.False(t, ok)
	})

	t.Run("an unknown key is not", func(t *testing.T) {
		_, ok := newSessions().get("nope", now)

		assert.False(t, ok)
	})

	t.Run("expired sessions are swept once enough pile up", func(t *testing.T) {
		s := newSessions()
		expired := session{expires: now.Add(-time.Minute)}

		for i := range minSweep {
			s.put(string(rune('a'))+time.Duration(i).String(), expired, now)
		}

		assert.Len(t, s.byKey, minSweep)

		s.put("fresh", live, now)

		assert.Len(t, s.byKey, 1)
	})
}
