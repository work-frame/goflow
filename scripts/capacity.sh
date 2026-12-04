#!/usr/bin/env bash
# The capacity test (Task 93): how many jobs per second one Render-sized API
# instance gets done, measured on this machine's Compose stack. Local only:
# cmd/loadgen refuses any API that isn't on this machine, and nothing here
# talks to Render or Neon.
#
#   docker compose up -d --wait
#   GOFLOW_API_URL=http://localhost:8080 ./bin/goflow login   # the LOCAL development account
#   ./scripts/capacity.sh
#
# For each shape it recreates the api container with compose.capacity.yaml
# (CPU, memory, no swap) and the API's own workers, and no worker
# containers, so the API runs every job on the CPU Render would give it:
#
#   free     0.1 CPU, 512 MB, 2 workers   (Render Free)
#   starter  0.5 CPU, 512 MB, 2 workers   (Render Starter)
#   starter  0.5 CPU, 512 MB, 4 workers
#
# Before measuring a shape it checks that Docker applied it: docker inspect
# and the container's cgroup (cpu.max, memory.max) must show exactly the
# shape, or it stops. During each run it reads the cgroup's counters: CPU
# time used, how often the CPU limit throttled the container, memory now
# and at its peak since the shape started.
#
# Each shape gets steady offered rates of 5, 10, 20, 50 and 100 sleep:0s
# jobs per second, 3 runs each: 10 s of warm-up, a 30 s measurement window,
# then creating stops and the window's jobs (the cohort) are followed until
# done, for up to 2 minutes. The knee is the first rate whose MEDIAN cohort
# completion is below 0.95 or whose median cohort p95 is above 2 s; the
# higher rates of that shape are skipped, and each skip is recorded. Between
# runs it waits for the queue to empty (the API's /metrics).
#
# Results go to ~/goflow-capacity/<UTC time>/, outside the repository:
# summary.txt (the header and the medians), runs.tsv (every run, from
# loadgen), cgroup.tsv (every run's counters), and each run's full report.
# When it ends, however it ends, the stack goes back to its usual shape.
#
# The numbers are local-PostgreSQL measurements with Docker's CPU limits,
# not a prediction of Render with Neon: Neon is across a network, and Render
# doesn't say how it enforces its CPU. About 30 to 60 minutes.
#
# Shorter, for a look: GOFLOW_CAPACITY_RATES="5 20" GOFLOW_CAPACITY_RUNS=1 ./scripts/capacity.sh
set -euo pipefail
cd "$(dirname "$0")/.."

api=http://localhost:8080
# compose.yaml's development value for /metrics: not a secret.
metrics_token=local-development-metrics-token-not-a-secret
rates=${GOFLOW_CAPACITY_RATES:-5 10 20 50 100}
runs=${GOFLOW_CAPACITY_RUNS:-3}
warmup=${GOFLOW_CAPACITY_WARMUP:-10s}
measure=${GOFLOW_CAPACITY_MEASURE:-30s}
drain=${GOFLOW_CAPACITY_DRAIN:-2m}
shapes=${GOFLOW_CAPACITY_SHAPES:-free:0.1:512:2 starter:0.5:512:2 starter:0.5:512:4} # name:CPUs:MB:workers

stop() { echo "stop: $*" >&2; exit 1; }
for c in docker curl awk git sort; do command -v "$c" >/dev/null || stop "$c is not installed"; done
[ -f /sys/fs/cgroup/cgroup.controllers ] || stop "this machine doesn't use cgroup v2, so the CPU throttling counters can't be read"

base=(docker compose -f compose.yaml)
shaped=(docker compose -f compose.yaml -f compose.capacity.yaml)

# The stack goes back to compose.yaml alone, whatever happened.
restore() {
	echo "==> back to the usual stack: no limits, 3 worker containers, API workers on"
	env -u GOFLOW_API_WORKERS -u GOFLOW_CAP_CPUS -u GOFLOW_CAP_MEM "${base[@]}" up -d --wait --force-recreate --scale worker=3 api worker >/dev/null ||
		echo "warning: the stack wasn't restored: run docker compose up -d --wait --force-recreate api worker" >&2
}

out="$HOME/goflow-capacity/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$out"
summary=$out/summary.txt
runs_tsv=$out/runs.tsv
cg_tsv=$out/cgroup.tsv
printf 'label\twall_s\tcpu_used_pct_of_limit\tperiods\tthrottled_periods\tthrottled_ms\tmem_current_mb\tmem_peak_mb\n' >"$cg_tsv"

go build -o bin/loadgen ./cmd/loadgen
echo "==> preflight: one job on the stack as it is"
if ! ./bin/loadgen -api "$api" -jobs 1 -wait 30s -label preflight >/dev/null; then
	stop "loadgen couldn't run one job. Is the stack up (docker compose up -d --wait) and are you logged in to the LOCAL API (GOFLOW_API_URL=http://localhost:8080 ./bin/goflow login, with the local development account)?"
fi
echo "==> building the api image from this checkout"
"${base[@]}" build api >/dev/null
trap restore EXIT

{
	echo "GoFlow capacity test (Task 93): local Compose stack and local PostgreSQL, Docker CPU limits."
	echo "Not a prediction of Render with Neon."
	echo "started   $(date -u +%FT%TZ)"
	echo "commit    $(git rev-parse --short HEAD)$(git diff --quiet HEAD || echo ' (with uncommitted changes)')"
	echo "image     $(docker image inspect -f '{{.Id}}' goflow:dev | cut -c1-19)"
	echo "docker    $(docker version --format '{{.Server.Version}}'), kernel $(uname -r)"
	echo "machine   $(awk -F': ' '/model name/ {print $2; exit}' /proc/cpuinfo), $(nproc) threads"
	echo "workload  sleep:0s jobs; warm-up $warmup, window $measure, drain up to $drain; $runs runs per rate; rates $rates"
	echo "knee      median cohort completion below 0.95, or median cohort p95 above 2 s"
} | tee "$summary"

# queue_left prints the jobs in the queue's three lists, or "x" if /metrics
# doesn't say.
queue_left() {
	curl -fsS -H "Authorization: Bearer $metrics_token" "$api/metrics" 2>/dev/null |
		awk '/^goflow_queue_jobs\{/ { s += $2; n++ } END { if (n == 0) print "x"; else print s + 0 }'
}

wait_drained() {
	local n=x
	for _ in $(seq 300); do
		n=$(queue_left)
		[ "$n" = 0 ] && return 0
		sleep 1
	done
	stop "the queue didn't empty within 5 minutes ($n left)"
}

# cgroup_dir prints the api container's cgroup directory (cgroup v2).
cgroup_dir() {
	local pid
	pid=$(docker inspect -f '{{.State.Pid}}' "$1")
	echo "/sys/fs/cgroup$(sed -n 's/^0:://p' "/proc/$pid/cgroup")"
}

# cpu_stat prints usage_usec nr_periods nr_throttled throttled_usec.
cpu_stat() {
	awk '{ v[$1] = $2 } END { print v["usage_usec"] + 0, v["nr_periods"] + 0, v["nr_throttled"] + 0, v["throttled_usec"] + 0 }' "$1/cpu.stat"
}

median() {
	sort -g | awk '{ a[NR] = $1 } END { if (NR == 0) { print "n/a"; exit } if (NR % 2) print a[(NR + 1) / 2]; else print (a[NR / 2] + a[NR / 2 + 1]) / 2 }'
}

# col_of KEY N FILE prints column N of the lines whose first column starts with KEY.
col_of() {
	awk -F'\t' -v k="$1" -v c="$2" 'index($1, k) == 1 { print $c }' "$3"
}

table=$out/table.tsv
printf 'shape\trate\truns\tcompletion\tp95_ms\tthroughput\trate_held\tcpu_pct_of_limit\tthrottled_pct\tmem_peak_mb\tverdict\n' >"$table"

for shape in $shapes; do
	IFS=: read -r name cpus mb workers <<<"$shape"
	label="$name ${cpus}cpu ${mb}MB ${workers}w"
	echo "==> $label" | tee -a "$summary"
	GOFLOW_CAP_CPUS=$cpus GOFLOW_CAP_MEM=${mb}m GOFLOW_API_WORKERS=$workers \
		"${shaped[@]}" up -d --wait --force-recreate --scale worker=0 api worker >/dev/null
	id=$("${base[@]}" ps -q api)

	# Docker must have applied the shape, and the kernel must hold it.
	want_cpu=$(awk -v c="$cpus" 'BEGIN { printf "%d", c * 1000000000 }')
	want_mem=$((mb * 1024 * 1024))
	read -r got_cpu got_mem got_swap <<<"$(docker inspect -f '{{.HostConfig.NanoCpus}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}' "$id")"
	if [ "$got_cpu" != "$want_cpu" ] || [ "$got_mem" != "$want_mem" ] || [ "$got_swap" != "$want_mem" ]; then
		stop "Docker didn't apply $label: NanoCpus $got_cpu (want $want_cpu), Memory $got_mem and MemorySwap $got_swap (want $want_mem)"
	fi
	dir=$(cgroup_dir "$id")
	[ -r "$dir/cpu.stat" ] && [ -r "$dir/cpu.max" ] && [ -r "$dir/memory.max" ] || stop "can't read the api container's cgroup files in $dir"
	read -r quota period <"$dir/cpu.max"
	cg_cpus=$(awk -v q="$quota" -v p="$period" 'BEGIN { if (q == "max") print "max"; else printf "%g", q / p }')
	cg_mem=$(cat "$dir/memory.max")
	if [ "$cg_cpus" != "$(awk -v c="$cpus" 'BEGIN { printf "%g", c }')" ] || [ "$cg_mem" != "$want_mem" ]; then
		stop "the kernel isn't holding $label: cgroup cpu.max $quota/$period ($cg_cpus CPUs), memory.max $cg_mem"
	fi
	echo "    applied: docker NanoCpus $got_cpu, Memory $got_mem, no swap; cgroup cpu.max $quota $period, memory.max $cg_mem" | tee -a "$summary"

	# The API's own pool must have started with the shape's workers.
	started=""
	for _ in $(seq 60); do
		started=$("${base[@]}" logs --no-log-prefix api 2>/dev/null | sed -n 's/.*msg="worker pool started" workers=\([0-9][0-9]*\).*/\1/p' | tail -1)
		[ -n "$started" ] && break
		sleep 1
	done
	[ "$started" = "$workers" ] || stop "the API's pool started with '${started:-no}' workers, want $workers"
	wait_drained

	past=""
	for rate in $rates; do
		key="$label|$rate|"
		if [ -n "$past" ]; then
			echo "    $rate/s: NOT RUN, past the knee at $past/s" | tee -a "$summary"
			printf '%s\t%s\t0\t\t\t\t\t\t\t\tnot run: past the knee at %s/s\n' "$label" "$rate" "$past" >>"$table"
			continue
		fi
		for run in $(seq "$runs"); do
			before=$(cpu_stat "$dir")
			t0=$(date +%s.%N)
			status=0
			./bin/loadgen -api "$api" -rate "$rate" -warmup "$warmup" -measure "$measure" -wait "$drain" \
				-workers "$workers" -label "$key$run" -tsv "$runs_tsv" >"$out/run-$name-$cpus-${workers}w-$rate-$run.txt" || status=$?
			t1=$(date +%s.%N)
			after=$(cpu_stat "$dir")
			case $status in
			0 | 1) ;; # 1: some cohort jobs dead or unfinished, which the report counts
			*) stop "loadgen couldn't run (exit $status): see $out/run-$name-$cpus-${workers}w-$rate-$run.txt" ;;
			esac
			mem_now=$(cat "$dir/memory.current")
			mem_peak=$(cat "$dir/memory.peak" 2>/dev/null || echo 0)
			awk -v l="$key$run" -v t0="$t0" -v t1="$t1" -v c="$cpus" -v b="$before" -v a="$after" -v mn="$mem_now" -v mp="$mem_peak" 'BEGIN {
				split(b, x, " "); split(a, y, " "); wall = t1 - t0
				printf "%s\t%.1f\t%.1f\t%d\t%d\t%d\t%.1f\t%.1f\n", l, wall, 100 * (y[1] - x[1]) / 1e6 / (wall * c),
					y[2] - x[2], y[3] - x[3], (y[4] - x[4]) / 1000, mn / 1048576, mp / 1048576 }' >>"$cg_tsv"
			echo "    $rate/s run $run: $(grep -E '^(completion|knee):' "$out/run-$name-$cpus-${workers}w-$rate-$run.txt" | tr -s ' ' | paste -sd ' ')"
			wait_drained
		done

		ratio=$(col_of "$key" 9 "$runs_tsv" | median)
		p95=$(col_of "$key" 11 "$runs_tsv" | median)
		tput=$(col_of "$key" 13 "$runs_tsv" | median)
		held=$(col_of "$key" 16 "$runs_tsv" | sort | uniq -c | awk '{ printf "%s%s x%s", sep, $2, $1; sep = ", " }')
		cpu=$(col_of "$key" 3 "$cg_tsv" | median)
		thr=$(paste <(col_of "$key" 4 "$cg_tsv") <(col_of "$key" 5 "$cg_tsv") | awk '{ printf "%.1f\n", $1 ? 100 * $2 / $1 : 0 }' | median)
		peak=$(col_of "$key" 8 "$cg_tsv" | sort -g | tail -1)
		verdict=$(awk -v r="$ratio" -v p="$p95" 'BEGIN { print (r < 0.95 || p > 2000) ? "PAST THE KNEE" : "below the knee" }')
		printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$label" "$rate" "$runs" "$ratio" "$p95" "$tput" "$held" "$cpu" "$thr" "$peak" "$verdict" >>"$table"
		echo "    $rate/s median of $runs: completion $ratio, p95 ${p95} ms, $tput jobs/s worked off; CPU ${cpu}% of the limit, throttled in ${thr}% of periods; rate held: $held => $verdict" | tee -a "$summary"
		if [ "$verdict" = "PAST THE KNEE" ]; then
			past=$rate
		fi
	done
done

{
	echo
	echo "finished  $(date -u +%FT%TZ)"
	echo
	column -t -s $'\t' "$table" 2>/dev/null || cat "$table"
} | tee -a "$summary"
echo "results: $out"
