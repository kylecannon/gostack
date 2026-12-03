package lifecycle_test

import (
	"bytes"
	"testing"

	"github.com/kylecannon/gostack/internal/lifecycle"
	"github.com/stretchr/testify/require"
)

func Test_Process(t *testing.T) {
	t.Run("Ready prints the marker after the ready hooks finish", func(t *testing.T) {
		h := newHookRoot(t)
		h.write("ready.d/hook.sh", "#!/bin/sh\necho from-hook\n", 0o755)
		var out bytes.Buffer
		hooks := lifecycle.NewHooks(h.root)
		hooks.Stdout = &out
		process := &lifecycle.Process{Hooks: hooks, Out: &out}
		require.False(t, process.IsReady())

		process.Ready(t.Context())

		require.Equal(t, "from-hook\nReady.\n", out.String())
		require.True(t, process.IsReady())
		require.True(t, hooks.Completed(lifecycle.StageReady))
	})

	t.Run("Ready prints the marker even when a hook fails", func(t *testing.T) {
		h := newHookRoot(t)
		h.write("ready.d/fail.sh", "#!/bin/sh\nexit 1\n", 0o755)
		var out bytes.Buffer
		process := &lifecycle.Process{Hooks: lifecycle.NewHooks(h.root), Out: &out}

		process.Ready(t.Context())

		require.Equal(t, "Ready.\n", out.String())
		require.True(t, process.IsReady())
	})

	t.Run("the stages run their own hooks in order", func(t *testing.T) {
		h := newHookRoot(t)
		for _, stage := range []string{"boot", "start", "ready", stageShutdown} {
			h.write(stage+".d/"+stage+".sh", appendBody, 0o755)
		}
		var out bytes.Buffer
		process := &lifecycle.Process{Hooks: lifecycle.NewHooks(h.root), Out: &out}

		process.Boot(t.Context())
		process.Start(t.Context())
		process.Ready(t.Context())
		require.True(t, process.IsReady())
		process.Shutdown(t.Context())

		require.False(t, process.IsReady(), "a shutting down process is not ready")
		require.Equal(t, []string{"boot.sh", "start.sh", "ready.sh", "shutdown.sh"}, h.ran())
	})

	t.Run("the zero value has no hooks", func(t *testing.T) {
		var process lifecycle.Process
		process.Out = &bytes.Buffer{}

		process.Boot(t.Context())
		process.Start(t.Context())
		process.Ready(t.Context())
		process.Shutdown(t.Context())

		require.False(t, process.IsReady())
	})
}

func Test_WriteStartupLine(t *testing.T) {
	var out bytes.Buffer

	lifecycle.WriteStartupLine(&out, "1.2.3")

	require.Equal(t, "gostack 1.2.3\n", out.String())
}
