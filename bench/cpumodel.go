package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
)

// cpuModelMain prints the CPU model this process sees. The load generator
// image runs it, so the model is the one a container gets: the VM's CPU under
// OrbStack and Docker Desktop, the runner's CPU on Linux.
func cpuModelMain(stdout io.Writer) error {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return fmt.Errorf("read /proc/cpuinfo: %w", err)
	}

	_, err = io.WriteString(stdout, parseCPUModel(string(raw))+"\n")
	if err != nil {
		return fmt.Errorf("write the CPU model: %w", err)
	}

	return nil
}

// cpuModel asks the load generator image, run once with the host's Docker, for
// the CPU model. A host that cannot say leaves it empty and the run goes on:
// the result then compares only with results that also have none.
func (r *runner) cpuModel(ctx context.Context) string {
	out, err := dockerOutput(ctx, cmdRun, "--rm", "--name", r.name("cpu"), r.opts.loadgenImage, "cpumodel")
	if err != nil {
		r.logf("cpu model: %v", err)

		return ""
	}

	return strings.TrimSpace(string(out))
}

// parseCPUModel reads the model from /proc/cpuinfo text. x86 has "model name".
// Arm kernels have none, so the implementer and part numbers identify the core
// (0x61 is Apple), and some report "Model" or "Hardware". The first processor
// is enough: a VM's cores share one model. Empty when the text has none of
// these.
func parseCPUModel(cpuinfo string) string {
	fields := map[string]string{}

	for line := range strings.SplitSeq(cpuinfo, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}

		key = strings.TrimSpace(key)

		_, seen := fields[key]
		if !seen {
			fields[key] = strings.Join(strings.Fields(value), " ")
		}
	}

	for _, key := range []string{"model name", "Model", "Hardware"} {
		if fields[key] != "" {
			return fields[key]
		}
	}

	if fields["CPU implementer"] != "" {
		return "arm implementer " + fields["CPU implementer"] + " part " + fields["CPU part"]
	}

	return ""
}
