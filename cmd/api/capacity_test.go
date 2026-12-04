package main

import (
	"strings"
	"testing"
)

// The capacity test's shapes (Task 93) are for this machine only: the
// override file limits only the api container, nothing hosted or in CI
// uses it, and the script checks Docker applied the shape before
// measuring, follows only the local API, and puts the stack back however
// it ends. It can't run in CI (it needs Docker), so its rules are read.
func TestCapacityTestStaysLocalAndChecksItsLimits(t *testing.T) {
	parallelTest(t)
	override := readRepoFile(t, "compose.capacity.yaml")
	for _, want := range []string{
		"cpus: ${GOFLOW_CAP_CPUS:?",
		"mem_limit: ${GOFLOW_CAP_MEM:?",
		"memswap_limit: ${GOFLOW_CAP_MEM:?",
	} {
		if !strings.Contains(override, want) {
			t.Errorf("compose.capacity.yaml lacks %q", want)
		}
	}
	if strings.Contains(override, "worker:") || strings.Contains(override, "postgres:") || strings.Contains(override, "image:") {
		t.Error("compose.capacity.yaml changes more than the api container's limits")
	}
	for _, f := range []string{"render.yaml", ".github/workflows/ci.yml", "compose.yaml", "scripts/check.sh", "Dockerfile", ".dockerignore"} {
		if strings.Contains(readRepoFile(t, f), "compose.capacity") {
			t.Errorf("%s uses compose.capacity.yaml: it is only for scripts/capacity.sh", f)
		}
	}

	script := readRepoFile(t, "scripts/capacity.sh")
	for _, want := range []string{
		"set -euo pipefail",
		"api=http://localhost:8080",
		`./bin/loadgen -api "$api" -rate "$rate"`,
		"trap restore EXIT",
		`"${base[@]}" up -d --wait --force-recreate --scale worker=3 api worker`,
		// The shape must be visible in Docker and in the kernel, or nothing is measured.
		`if [ "$got_cpu" != "$want_cpu" ] || [ "$got_mem" != "$want_mem" ] || [ "$got_swap" != "$want_mem" ]; then`,
		`stop "the kernel isn't holding $label`,
		`"$dir/cpu.stat"`,
		`"$dir/memory.peak"`,
		// Medians decide the knee, and every skipped rate is written down.
		`ratio=$(col_of "$key" 9 "$runs_tsv" | median)`,
		`print (r < 0.95 || p > 2000) ? "PAST THE KNEE" : "below the knee"`,
		`not run: past the knee at %s/s`,
		`out="$HOME/goflow-capacity/`,
		"wait_drained",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("scripts/capacity.sh lacks %q", want)
		}
	}
	if strings.Index(script, "trap restore EXIT") > strings.Index(script, `"${shaped[@]}" up`) {
		t.Error("scripts/capacity.sh changes the stack before it can put it back")
	}
	// Nothing hosted, no database URL, and no command that removes data.
	for _, banned := range []string{"onrender.com", "neon.tech", "GOFLOW_DATABASE_URL", "compose down", "down -v", "volume rm"} {
		if strings.Contains(script, banned) {
			t.Errorf("scripts/capacity.sh contains %q", banned)
		}
	}
}
