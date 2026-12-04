// Command loadgen measures how fast the GoFlow API on this machine gets jobs
// done (Task 56). It refuses any API that isn't on this machine.
//
//	./bin/goflow login                       # once: loadgen uses the saved login
//	./bin/loadgen -jobs 500 -workers 6        # see scripts/loadtest.sh
//	./bin/loadgen -rate 20 -warmup 10s -measure 30s   # paced: see scripts/capacity.sh
//
// It exits 1 when a job failed to be created, ended dead or didn't finish
// in time, so a script can't mistake a partial run for a result.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/work-frame/goflow/internal/client"
	"github.com/work-frame/goflow/internal/credentials"
	"github.com/work-frame/goflow/internal/loadgen"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("loadgen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	api := fs.String("api", envOr("GOFLOW_API_URL", "http://localhost:8080"), "the API on this machine (only localhost or a loopback address)")
	jobs := fs.Int("jobs", 500, "jobs to create")
	concurrency := fs.Int("concurrency", 20, "create requests in flight at once")
	wait := fs.Duration("wait", 2*time.Minute, "how long jobs have to finish after the last create")
	workers := fs.Int("workers", 0, "workers running the jobs, as counted by scripts/loadtest.sh (printed in the report)")
	label := fs.String("label", "", "a name for this run in the report")
	keep := fs.Bool("keep", false, "keep the created jobs instead of deleting them after the report")
	rate := fs.Float64("rate", 0, "create this many jobs per second, evenly spaced (a paced run; -jobs is then ignored)")
	warmup := fs.Duration("warmup", 10*time.Second, "paced run: create at the rate for this long before measuring; these jobs aren't counted")
	measure := fs.Duration("measure", 30*time.Second, "paced run: the measurement window; its jobs are the cohort, followed until done or -wait runs out")
	tsv := fs.String("tsv", "", "paced run: also append one tab-separated result line to this file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// Refuse before reading credentials or sending anything.
	if err := loadgen.CheckLocal(*api); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	path, err := credentials.DefaultPath()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	token, err := credentials.File{Path: path}.TokenFor(*api, time.Now())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if token == "" {
		fmt.Fprintf(stderr, "loadgen: not logged in to %s: run goflow login first (with GOFLOW_API_URL=%s)\n", *api, *api)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rep, err := loadgen.Run(ctx, loadgen.Config{API: *api, Token: token, Jobs: *jobs, Concurrency: *concurrency, Wait: *wait,
		Rate: *rate, Warmup: *warmup, Measure: *measure})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	printReport(stdout, *label, *workers, rep)
	if rep.Window != nil && *tsv != "" {
		if err := appendTSV(*tsv, *label, *workers, rep.Window); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if !*keep {
		// After the report, so deleting doesn't count as load.
		deleted := deleteJobs(context.Background(), client.New(*api, token), rep.JobIDs)
		fmt.Fprintf(stdout, "cleanup:      deleted %d of %d jobs (-keep to keep them)\n", deleted, len(rep.JobIDs))
	}
	if len(rep.CreateErrors) > 0 || len(rep.Dead) > 0 || len(rep.Unfinished) > 0 {
		return 1
	}
	return 0
}

func printReport(w io.Writer, label string, workers int, r loadgen.Report) {
	if label != "" {
		fmt.Fprintf(w, "run:          %s\n", label)
	}
	if workers > 0 {
		fmt.Fprintf(w, "workers:      %d\n", workers)
	}
	fmt.Fprintf(w, "jobs:         %d requested, %d created, %d completed, %d dead, %d unfinished, %d create errors\n",
		r.Requested, r.Created, r.Completed, len(r.Dead), len(r.Unfinished), len(r.CreateErrors))
	fmt.Fprintf(w, "creates:      %.1f jobs/s (%d created in %v, first request to last response)\n",
		r.CreateRate, r.Created, r.CreatesTook.Round(time.Millisecond))
	fmt.Fprintf(w, "throughput:   %.1f jobs/s (%d completed in %v, first create to last completion)\n",
		r.PerSecond, r.Completed, r.Elapsed.Round(time.Millisecond))
	fmt.Fprintf(w, "create→done:  p50 %v  p95 %v  p99 %v\n", r.P50.Round(time.Millisecond), r.P95.Round(time.Millisecond), r.P99.Round(time.Millisecond))
	fmt.Fprintf(w, "seen by:      %d events, %d polls\n", r.SeenByEvent, r.SeenByPoll)
	if win := r.Window; win != nil {
		fmt.Fprintf(w, "offered:      %.1f jobs/s; cohort = the %d jobs scheduled in the %v window, followed until done\n", win.Offered, win.Scheduled, win.Measure)
		fmt.Fprintf(w, "cohort:       %d created, %d completed, %d dead, %d unfinished when the wait ran out\n",
			win.Created, win.Completed, len(win.Dead), len(win.Unfinished))
		fmt.Fprintf(w, "completion:   %.3f of the cohort completed; %.1f jobs/s worked off (window start to its last completion)\n", win.CompletionRatio, win.Throughput)
		fmt.Fprintf(w, "cohort time:  p50 %v  p95 %v  p99 %v\n", win.P50.Round(time.Millisecond), win.P95.Round(time.Millisecond), win.P99.Round(time.Millisecond))
		held := "held"
		if !win.RateHeld {
			held = "NOT held: the numbers say nothing reliable about this rate"
		}
		fmt.Fprintf(w, "schedule:     %s (p95 create lag %v, %d creates more than %v late)\n", held, win.CreateLagP95.Round(time.Millisecond), win.LateCreates, loadgen.LateAfter)
		verdict := "below the knee"
		if loadgen.PastKnee(win.CompletionRatio, win.P95) {
			verdict = "PAST THE KNEE (completion under 0.95 or p95 over 2s)"
		}
		fmt.Fprintf(w, "knee:         %s\n", verdict)
		for _, id := range win.Unfinished {
			fmt.Fprintf(w, "incomplete:   %s\n", id)
		}
	}
	for _, e := range r.CreateErrors {
		fmt.Fprintf(w, "create error: %s\n", e)
	}
	for _, id := range r.Dead {
		fmt.Fprintf(w, "dead:         %s\n", id)
	}
	for _, id := range r.Unfinished {
		fmt.Fprintf(w, "unfinished:   %s\n", id)
	}
}

// deleteJobs deletes the run's jobs, ten at a time, and returns how many
// went.
func deleteJobs(ctx context.Context, c *client.Client, ids []string) int {
	var deleted atomic.Int64
	sem := make(chan struct{}, 10)
	var wg sync.WaitGroup
	for _, id := range ids {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			delCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if c.Delete(delCtx, id) == nil {
				deleted.Add(1)
			}
		}()
	}
	wg.Wait()
	return int(deleted.Load())
}

// TSVHeader names appendTSV's columns.
const TSVHeader = "label\tworkers\toffered\tscheduled\tcreated\tcompleted\tdead\tunfinished\tratio\tp50_ms\tp95_ms\tp99_ms\tthroughput\tlag_p95_ms\tlate\trate_held\tpast_knee"

// appendTSV adds one line per paced run, for scripts/capacity.sh to take
// medians from. The file gets the header first if it is new or empty.
func appendTSV(path, label string, workers int, w *loadgen.Window) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		fmt.Fprintln(f, TSVHeader)
	}
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	_, err = fmt.Fprintf(f, "%s\t%d\t%g\t%d\t%d\t%d\t%d\t%d\t%.4f\t%d\t%d\t%d\t%.2f\t%d\t%d\t%t\t%t\n",
		strings.ReplaceAll(label, "\t", " "), workers, w.Offered, w.Scheduled, w.Created, w.Completed, len(w.Dead), len(w.Unfinished),
		w.CompletionRatio, ms(w.P50), ms(w.P95), ms(w.P99), w.Throughput, ms(w.CreateLagP95), w.LateCreates, w.RateHeld,
		loadgen.PastKnee(w.CompletionRatio, w.P95))
	return err
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
