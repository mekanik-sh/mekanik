package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// Exec runs any command as a check: exit 0 is healthy, any other exit is
// unhealthy with the first line of output as the message. It is the hook for
// hardware and tests this agent has no built-in check for.
type Exec struct {
	CheckName string
	Condition string
	Command   []string
}

func (e *Exec) Name() string         { return e.CheckName }
func (e *Exec) Conditions() []string { return []string{e.Condition} }

func (e *Exec) Run(ctx context.Context) ([]Result, error) {
	out, err := runCommand(ctx, e.Command)
	if err == nil {
		return []Result{healthy(e.Condition, firstLine(out))}, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		return []Result{{Condition: e.Condition, Reason: "CheckCommandFailed",
			Message: fmt.Sprintf("exit %d: %s", exit.ExitCode(), firstLine(out))}}, nil
	}
	return nil, err
}

// Fake reports whatever a JSON file says, for tests and trial clusters:
//
//	{"GPUXidError": {"healthy": false, "message": "injected", "faultyDevices": ["GPU-1"]}}
//
// Conditions the file does not mention, and a file that does not exist, are healthy.
type Fake struct {
	CheckName  string
	Path       string
	Owned      []string
	DeviceList []string
}

type fakeEntry struct {
	Healthy       bool     `json:"healthy"`
	Message       string   `json:"message,omitempty"`
	FaultyDevices []string `json:"faultyDevices,omitempty"`
}

func (f *Fake) Name() string                     { return f.CheckName }
func (f *Fake) Conditions() []string             { return f.Owned }
func (f *Fake) Devices() []string                { return f.DeviceList }
func (f *Fake) UUIDForPCI(address string) string { return "" }

func (f *Fake) Run(_ context.Context) ([]Result, error) {
	entries := map[string]fakeEntry{}
	data, err := os.ReadFile(f.Path)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, fmt.Errorf("fake check file %s: %w", f.Path, err)
		}
	}
	var results []Result
	for _, c := range f.Owned {
		entry, ok := entries[c]
		if !ok || entry.Healthy {
			results = append(results, healthy(c, entry.Message))
			continue
		}
		results = append(results, Result{Condition: c, Reason: "Injected", Message: entry.Message, FaultyDevices: entry.FaultyDevices})
	}
	return results, nil
}
