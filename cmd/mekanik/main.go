// mekanik tests the NVIDIA GPUs of one Linux server. It needs the NVIDIA
// driver and nothing else: no Kubernetes, no CUDA toolkit, no container.
//
//	mekanik check   an acceptance test: hardware checks plus a burn-in, one report
//	mekanik watch   the hardware checks on a cycle, sent to a Mekanik Fleet server
//
// It only reads and computes. It never resets a GPU, reboots or stops a job.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// nvidiaSmi is the driver's own tool, and the flag that replaces it.
const nvidiaSmi = "nvidia-smi"

// Exit codes of check.
const (
	exitPass       = 0
	exitFail       = 1
	exitIncomplete = 2
	exitDelivery   = 3 // tested, but the report could not be written or sent
)

// maxWatchInterval stays well below the five minutes after which Mekanik
// Fleet treats the time between two reports as unobserved.
const maxWatchInterval = 2 * time.Minute

const usage = `Usage:
  mekanik check [flags]   test this server's GPUs and write a PASS or FAIL report
  mekanik watch [flags]   keep checking and send each result to Mekanik Fleet
  mekanik version

Run "mekanik check -h" or "mekanik watch -h" for the flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitIncomplete
	}
	switch args[0] {
	case "check":
		return runCheck(ctx, args[1:], stdout, stderr)
	case "watch":
		return runWatch(ctx, args[1:], stdout, stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return exitPass
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitPass
	}
	_, _ = fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
	return exitIncomplete
}

// commonFlags registers the flags both commands take.
func commonFlags(fs *flag.FlagSet, o *options) {
	host, _ := os.Hostname()
	fs.StringVar(&o.server, "server", host, "name of this server in the report; keep it the same between runs")
	fs.IntVar(&o.expectGPUs, "expect-gpus", 0, "how many GPUs the server should have; 0 does not check the count")
	fs.IntVar(&o.maxTempC, "max-temp", 90, "temperature in Celsius at which a GPU fails")
	fs.StringVar(&o.kernelLog, "kernel-log", "/dev/kmsg", "kernel log to read Xid errors from; needs root")
	fs.Func(nvidiaSmi, `how to run nvidia-smi, for example "/usr/bin/nvidia-smi"`, func(s string) error {
		if o.nvidiaSmi = strings.Fields(s); len(o.nvidiaSmi) == 0 {
			return errors.New("empty command")
		}
		return nil
	})
	fs.Func("ignore-xid-before", "ignore Xid errors logged before this RFC 3339 time, for example after a GPU reset",
		func(s string) (err error) {
			o.xidSince, err = time.Parse(time.RFC3339, s)
			return err
		})
	fs.StringVar(&o.fleetURL, "fleet", "", "address of a Mekanik Fleet server to send the report to; "+
		"the token is read from "+tokenEnv)
	fs.BoolVar(&o.insecureHTTP, "insecure-http", false, "allow sending the token over plain http to another machine")
}

func parse(fs *flag.FlagSet, o *options, args []string) (int, bool) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitPass, false
	} else if err != nil {
		return exitIncomplete, false
	}
	var problem error
	switch {
	case fs.NArg() > 0:
		problem = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case strings.TrimSpace(o.server) == "":
		problem = errors.New("--server is required: the hostname could not be read")
	case o.fleetURL != "":
		problem = checkFleetURL(o.fleetURL, os.Getenv(tokenEnv), o.insecureHTTP)
	}
	if problem != nil {
		_, _ = fmt.Fprintln(fs.Output(), problem)
		return exitIncomplete, false
	}
	return 0, true
}

func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o := options{nvidiaSmi: []string{nvidiaSmi}, sampleEvery: 5 * time.Second}
	var htmlPath, jsonPath string
	fs := flag.NewFlagSet("mekanik check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	commonFlags(fs, &o)
	fs.DurationVar(&o.burnIn, "burn-in", time.Hour,
		"how long to load every GPU; 0 skips it, and the result is then INCOMPLETE")
	fs.StringVar(&o.gputest, "gputest", defaultGPUTest(), "the gputest program that loads the GPUs")
	fs.StringVar(&htmlPath, "report", "", "write the report as a web page to this file")
	fs.StringVar(&jsonPath, "json", "", "write the report as JSON to this file")
	if code, ok := parse(fs, &o, args); !ok {
		return code
	}
	if o.burnIn > 0 {
		_, _ = fmt.Fprintf(stderr, "Testing %s, about %s. Every GPU will be under heavy load.\n", o.server, o.burnIn)
	}
	report := acceptance(ctx, o)
	_, _ = fmt.Fprint(stdout, report.Text())

	delivered := true
	deliver := func(what string, err error) {
		if err != nil {
			delivered = false
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", what, err)
		}
	}
	body, err := json.MarshalIndent(report, "", "  ")
	deliver("encoding the report", err)
	if jsonPath != "" {
		deliver("writing the JSON report", os.WriteFile(jsonPath, append(body, '\n'), 0o644))
	}
	if htmlPath != "" {
		page, err := report.HTML()
		deliver("building the report page", err)
		deliver("writing the report page", os.WriteFile(htmlPath, page, 0o644))
	}
	if o.fleetURL != "" {
		// Still send the report of a test that was interrupted.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		deliver("sending the report", send(sctx, o.fleetURL, os.Getenv(tokenEnv), body))
	}
	switch {
	case !delivered:
		return exitDelivery
	case report.Verdict == verdictPass:
		return exitPass
	case report.Verdict == verdictFail:
		return exitFail
	}
	return exitIncomplete
}

func runWatch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o := options{nvidiaSmi: []string{nvidiaSmi}}
	var every time.Duration
	var once bool
	fs := flag.NewFlagSet("mekanik watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	commonFlags(fs, &o)
	fs.DurationVar(&every, "interval", time.Minute, "time between checks, at most "+maxWatchInterval.String())
	fs.BoolVar(&once, "once", false, "check and send once, then exit")
	if code, ok := parse(fs, &o, args); !ok {
		return code
	}
	if o.fleetURL == "" || every <= 0 || every > maxWatchInterval {
		_, _ = fmt.Fprintf(stderr, "watch needs --fleet, and an --interval above 0 and at most %s\n", maxWatchInterval)
		return exitIncomplete
	}
	p := newProbe(o)
	last := ""
	cycle := func() bool {
		report := p.snapshot(ctx)
		if ctx.Err() != nil {
			return false
		}
		if state := report.summary(); state != last {
			_, _ = fmt.Fprintf(stdout, "%s %s\n", report.Finished.Format(time.RFC3339), state)
			last = state
		}
		body, err := json.Marshal(report)
		if err == nil {
			sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = send(sctx, o.fleetURL, os.Getenv(tokenEnv), body)
			cancel()
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s sending: %v\n", time.Now().UTC().Format(time.RFC3339), err)
		}
		return err == nil
	}
	ok := cycle()
	if once {
		if !ok {
			return exitDelivery
		}
		return exitPass
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return exitPass
		case <-ticker.C:
			cycle()
		}
	}
}

// defaultGPUTest prefers the gputest that was installed next to this program.
func defaultGPUTest() string {
	if self, err := os.Executable(); err == nil {
		if path := filepath.Join(filepath.Dir(self), "gputest"); fileExists(path) {
			return path
		}
	}
	return "gputest"
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
