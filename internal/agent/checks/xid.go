package checks

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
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
//
// A fatal code is latched per device: the condition stays bad until the node
// reboots or the agent has reset that device. Time passing alone does not
// clear it, because a GPU that has stopped logging is not a GPU that works.
type Xid struct {
	CheckName string
	// Path is the kernel log to follow, normally /dev/kmsg.
	Path string
	// ClearAfter, when set, also clears a fatal code this long after it was
	// last seen. Zero, the default, never clears by time.
	ClearAfter time.Duration
	// StatePath is where latched codes are kept so they survive an agent
	// restart. Empty keeps them in memory only.
	StatePath string
	// BootIDPath identifies the current boot; latched codes from another boot are dropped.
	BootIDPath string
	Fatal      map[int]bool
	Ignore     map[int]bool
	// BootTime converts kmsg timestamps to wall time; zero means stamp lines as they are read.
	BootTime time.Time
	Now      func() time.Time

	mu      sync.Mutex
	started bool
	readErr error
	opened  bool
	state   xidState
}

// XidEvent is the latest fatal code seen on one device.
type XidEvent struct {
	Kind string    `json:"kind"`
	Code int       `json:"code"`
	At   time.Time `json:"at"`
}

type xidState struct {
	BootID string `json:"bootID"`
	// Active is keyed by the PCI address as the driver printed it.
	Active map[string]XidEvent `json:"active,omitempty"`
	// Cleared is when each device was last reset; older log records are ignored.
	Cleared map[string]time.Time `json:"cleared,omitempty"`
	// ClearedAll is when every device was last reset.
	ClearedAll time.Time `json:"clearedAll,omitempty"`
}

// NewXid builds the check. gpuModel selects the family overrides that apply.
func NewXid(name, path string, clearAfter time.Duration, fatal, ignore []int, families []XidFamily, gpuModel string) *Xid {
	if len(fatal) == 0 {
		fatal = DefaultFatalXids
	}
	x := &Xid{CheckName: name, Path: path, ClearAfter: clearAfter, Fatal: map[int]bool{}, Ignore: map[int]bool{}, Now: time.Now,
		BootIDPath: "/proc/sys/kernel/random/boot_id"}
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
	return x
}

func (x *Xid) Name() string         { return x.CheckName }
func (x *Xid) Conditions() []string { return []string{ConditionGPUXidError} }

func (x *Xid) Run(ctx context.Context) ([]Result, error) {
	x.mu.Lock()
	if !x.started {
		x.started = true
		x.load()
		go x.follow()
	}
	x.mu.Unlock()

	// Give the first open a moment so a missing log fails this cycle, not the next.
	for range 20 {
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
	if x.ClearAfter > 0 {
		expired := false
		for pci, ev := range x.state.Active {
			if x.Now().Sub(ev.At) >= x.ClearAfter {
				delete(x.state.Active, pci)
				expired = true
			}
		}
		if expired {
			x.save()
		}
	}
	if len(x.state.Active) == 0 {
		return []Result{healthy(ConditionGPUXidError, "no fatal Xid since the last reset or reboot")}, nil
	}
	pcis := make([]string, 0, len(x.state.Active))
	for pci := range x.state.Active {
		pcis = append(pcis, pci)
	}
	slices.Sort(pcis)
	res := Result{Condition: ConditionGPUXidError, FaultyDevices: pcis}
	var parts []string
	var latest time.Time
	for _, pci := range pcis {
		ev := x.state.Active[pci]
		parts = append(parts, fmt.Sprintf("%s %d on %s at %s", ev.Kind, ev.Code, pci, ev.At.UTC().Format(time.RFC3339)))
		if !ev.At.Before(latest) {
			latest, res.Reason = ev.At, "Fatal"+ev.Kind
		}
	}
	res.Message = strings.Join(parts, "; ") + "; stays until the device is reset or the node reboots"
	return []Result{res}, nil
}

// DevicesReset records that devices were reset at the given time, clearing
// their latched codes. reset reports whether the device at a PCI address was
// among them; nil means every device was.
func (x *Xid) DevicesReset(at time.Time, reset func(pci string) bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if reset == nil {
		x.state.Active, x.state.Cleared, x.state.ClearedAll = nil, nil, at
		x.save()
		return
	}
	for pci := range x.state.Active {
		if reset(pci) {
			delete(x.state.Active, pci)
			if x.state.Cleared == nil {
				x.state.Cleared = map[string]time.Time{}
			}
			x.state.Cleared[pci] = at
		}
	}
	x.save()
}

func (x *Xid) bootID() string {
	data, err := os.ReadFile(x.BootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// load restores latched codes written during this boot. Callers hold x.mu.
func (x *Xid) load() {
	boot := x.bootID()
	saved := xidState{}
	if x.StatePath != "" {
		if data, err := os.ReadFile(x.StatePath); err == nil {
			_ = json.Unmarshal(data, &saved)
		}
	}
	if saved.BootID != boot || boot == "" {
		saved = xidState{} // a reboot resets every device
	}
	saved.BootID = boot
	if x.state.ClearedAll.After(saved.ClearedAll) { // set before the first Run
		saved.ClearedAll = x.state.ClearedAll
	}
	for pci, ev := range x.state.Active { // anything observed before the first Run
		if saved.Active == nil {
			saved.Active = map[string]XidEvent{}
		}
		saved.Active[pci] = ev
	}
	x.state = saved
}

// save is best effort: the kernel log is replayed when the agent restarts,
// so a lost state file only matters once the record has left the ring buffer.
// Callers hold x.mu.
func (x *Xid) save() {
	if x.StatePath == "" {
		return
	}
	data, err := json.Marshal(x.state)
	if err != nil {
		return
	}
	tmp := x.StatePath + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, x.StatePath)
	}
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
	at, pci := x.lineTime(line), m[2]
	x.mu.Lock()
	defer x.mu.Unlock()
	if !at.After(x.state.ClearedAll) || !at.After(x.state.Cleared[pci]) {
		return // logged before the device was last reset
	}
	if prev, ok := x.state.Active[pci]; ok && !at.After(prev.At) {
		return // a replayed record
	}
	if x.state.Active == nil {
		x.state.Active = map[string]XidEvent{}
	}
	x.state.Active[pci] = XidEvent{Kind: m[1], Code: code, At: at}
	x.save()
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
