package checks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultFatalXids is a starting point, not a catalogue. Which codes are fatal
// differs by GPU generation; tune it per fleet with Fatal, Ignore and Families.
var DefaultFatalXids = []int{48, 62, 64, 74, 79, 95, 119, 120}

var xidPattern = regexp.MustCompile(`(S?Xid) \((PCI:[0-9a-fA-F:.]+)\): (\d+)`)

// XidFamily adjusts the fatal and ignored codes for GPU models whose name contains Match.
type XidFamily struct {
	Match  string `json:"match"`
	Fatal  []int  `json:"fatal,omitempty"`
	Ignore []int  `json:"ignore,omitempty"`
}

// Xid reads NVIDIA Xid and SXid errors straight from the kernel log, so they
// are seen even when the driver's own tooling is hung.
type Xid struct {
	CheckName string
	// Path is the kernel log to follow, normally /dev/kmsg.
	Path string
	// ClearAfter is how long after the last fatal code the condition stays bad.
	ClearAfter time.Duration
	Fatal      map[int]bool
	Ignore     map[int]bool
	// BootTime converts kmsg timestamps to wall time; zero means stamp lines as they are read.
	BootTime time.Time
	Now      func() time.Time

	mu       sync.Mutex
	started  bool
	readErr  error
	opened   bool
	lastAt   time.Time
	lastCode int
	lastKind string
	lastPCI  string
}

// NewXid builds the check. gpuModel selects the family overrides that apply.
func NewXid(name, path string, clearAfter time.Duration, fatal, ignore []int, families []XidFamily, gpuModel string) *Xid {
	if len(fatal) == 0 {
		fatal = DefaultFatalXids
	}
	x := &Xid{CheckName: name, Path: path, ClearAfter: clearAfter, Fatal: map[int]bool{}, Ignore: map[int]bool{}, Now: time.Now}
	for _, c := range fatal {
		x.Fatal[c] = true
	}
	for _, c := range ignore {
		x.Ignore[c] = true
	}
	for _, f := range families {
		if f.Match == "" || !strings.Contains(strings.ToLower(gpuModel), strings.ToLower(f.Match)) {
			continue
		}
		for _, c := range f.Fatal {
			x.Fatal[c] = true
		}
		for _, c := range f.Ignore {
			x.Ignore[c] = true
		}
	}
	if x.Path == "" {
		x.Path = "/dev/kmsg"
	}
	if x.ClearAfter == 0 {
		x.ClearAfter = 2 * time.Minute
	}
	return x
}

func (x *Xid) Name() string         { return x.CheckName }
func (x *Xid) Conditions() []string { return []string{ConditionGPUXidError} }

func (x *Xid) Run(ctx context.Context) ([]Result, error) {
	x.mu.Lock()
	if !x.started {
		x.started = true
		go x.follow()
	}
	x.mu.Unlock()

	// Give the first open a moment so a missing log fails this cycle, not the next.
	for i := 0; i < 20; i++ {
		x.mu.Lock()
		settled := x.opened || x.readErr != nil
		x.mu.Unlock()
		if settled {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}

	x.mu.Lock()
	defer x.mu.Unlock()
	if x.readErr != nil {
		return nil, errors.Join(ErrDependencyMissing, fmt.Errorf("kernel log %s: %w", x.Path, x.readErr))
	}
	if !x.opened {
		return nil, fmt.Errorf("kernel log %s could not be opened yet", x.Path)
	}
	if !x.lastAt.IsZero() && x.Now().Sub(x.lastAt) < x.ClearAfter {
		return []Result{{
			Condition: ConditionGPUXidError, Reason: "Fatal" + x.lastKind,
			Message:       fmt.Sprintf("%s %d on %s at %s", x.lastKind, x.lastCode, x.lastPCI, x.lastAt.UTC().Format(time.RFC3339)),
			FaultyDevices: []string{x.lastPCI},
		}}, nil
	}
	return []Result{healthy(ConditionGPUXidError, "no fatal Xid in the last "+x.ClearAfter.String())}, nil
}

// follow tails the kernel log for the life of the process. Only a failure to
// open the log is an error: /dev/kmsg legitimately fails a read when the ring
// buffer wraps, and reopening it replays the buffer, which is harmless because
// records carry their own timestamps. A regular file is resumed where the
// last pass stopped, so its lines are not seen twice.
func (x *Xid) follow() {
	var offset int64
	for {
		f, err := os.Open(x.Path)
		x.mu.Lock()
		x.readErr = err
		x.opened = x.opened || err == nil
		x.mu.Unlock()
		if err == nil {
			if info, serr := f.Stat(); serr == nil && info.Mode().IsRegular() {
				if info.Size() < offset {
					offset = 0 // rotated or truncated
				}
				_, _ = f.Seek(offset, io.SeekStart)
				offset += x.scan(f)
			} else {
				x.scan(f)
			}
			_ = f.Close()
		}
		time.Sleep(2 * time.Second)
	}
}

// scan consumes complete log lines until the reader ends or fails, and
// returns how many bytes it consumed.
func (x *Xid) scan(r io.Reader) int64 {
	var consumed int64
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return consumed // a partial last line is left for the next pass
		}
		consumed += int64(len(line))
		x.observe(line)
	}
}

func (x *Xid) observe(line string) {
	m := xidPattern.FindStringSubmatch(line)
	if m == nil {
		return
	}
	code, err := strconv.Atoi(m[3])
	if err != nil || x.Ignore[code] || !x.Fatal[code] {
		return
	}
	at := x.lineTime(line)
	x.mu.Lock()
	defer x.mu.Unlock()
	if at.After(x.lastAt) {
		x.lastAt, x.lastCode, x.lastKind, x.lastPCI = at, code, m[1], m[2]
	}
}

// lineTime reads the microseconds-since-boot field of a /dev/kmsg record
// ("prio,seq,usec,flags;message"). Lines in any other format are stamped now.
func (x *Xid) lineTime(line string) time.Time {
	if head, _, ok := strings.Cut(line, ";"); ok && !x.BootTime.IsZero() {
		if f := strings.Split(head, ","); len(f) >= 3 {
			if usec, err := strconv.ParseInt(f[2], 10, 64); err == nil {
				return x.BootTime.Add(time.Duration(usec) * time.Microsecond)
			}
		}
	}
	return x.Now()
}

// BootTime derives the boot time from /proc/uptime; zero when unavailable.
func BootTime() time.Time {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return time.Time{}
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return time.Time{}
	}
	up, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return time.Time{}
	}
	return time.Now().Add(-time.Duration(up * float64(time.Second)))
}
