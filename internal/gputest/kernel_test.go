package gputest

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// Fixed values, so a change to Expected that is not also made in kernel.cu
// (or the other way round) cannot pass unnoticed: these were confirmed
// against a real GPU.
func TestExpectedIsPinned(t *testing.T) {
	for _, c := range []struct {
		i, seed uint64
		rounds  uint32
		want    uint64
	}{
		{0, 0, 0, 0},
		{1, 0, 0, step},
		{0, 1, 1, 0x5692161d100b05e5},
		{12345, 42, 64, 0x1a4ed9817ba97089},
	} {
		if got := Expected(c.i, c.seed, c.rounds); got != c.want {
			t.Errorf("Expected(%d, %d, %d) = %#x, want %#x", c.i, c.seed, c.rounds, got, c.want)
		}
	}
}

func TestVerify(t *testing.T) {
	got := make([]uint64, 1000)
	for i := range got {
		got[i] = Expected(uint64(i), 7, 8)
	}
	if wrong, first := Verify(got, 7, 8); wrong != 0 || first != nil {
		t.Fatalf("correct data reported %d wrong", wrong)
	}
	got[10] ^= 1 << 40 // one flipped bit
	got[500]++
	wrong, first := Verify(got, 7, 8)
	if wrong != 2 || first == nil || first.Index != 10 || first.Got^first.Want != 1<<40 {
		t.Fatalf("wrong=%d first=%+v", wrong, first)
	}
}

func TestPTXHasTheEntry(t *testing.T) {
	if !bytes.Contains(PTX, []byte(".entry "+Entry+"(")) {
		t.Fatal("kernel.ptx does not define " + Entry)
	}
}

func TestCompareChunk(t *testing.T) {
	const seed, rounds, base = 9, 4, 1000
	fill := func() []uint64 {
		out := make([]uint64, 64)
		for i := range out {
			out[i] = Expected(base+uint64(i), seed, rounds)
		}
		return out
	}
	a, b := fill(), fill()
	wrong, sampled, first := CompareChunk(a, b, base, seed, rounds, 8, 1)
	if wrong != 0 || sampled != 8 || first != nil {
		t.Fatalf("clean chunk: wrong=%d sampled=%d first=%v", wrong, sampled, first)
	}
	// A transient fault: one copy differs. Caught at any index, sampled or not.
	a[3] ^= 1
	wrong, _, first = CompareChunk(a, b, base, seed, rounds, 8, 5)
	if wrong != 1 || first == nil || first.Index != base+3 || first.Pass != 5 ||
		first.Second != first.Want || first.First == first.Want {
		t.Fatalf("transient: wrong=%d first=%+v", wrong, first)
	}
	// A systematic fault: both copies agree and are wrong. Caught where sampled.
	a, b = fill(), fill()
	for i := range a {
		a[i]++
		b[i]++
	}
	if wrong, sampled, _ := CompareChunk(a, b, base, seed, rounds, 8, 1); wrong != sampled || wrong != 8 {
		t.Fatalf("systematic: wrong=%d sampled=%d", wrong, sampled)
	}
}

func TestTuneRoundsAndStride(t *testing.T) {
	if got := TuneRounds(64, time.Millisecond, 2*time.Second); got != 128000 {
		t.Errorf("TuneRounds = %d, want 128000", got)
	}
	if got := TuneRounds(64, time.Hour, time.Second); got != MinRounds {
		t.Errorf("slow GPU: %d, want the minimum", got)
	}
	if got := TuneRounds(64, 0, time.Hour); got != MaxRounds {
		t.Errorf("fast GPU: %d, want the maximum", got)
	}
	if got := SampleStride(1<<20, 1000); got != (1<<20)/100000 {
		t.Errorf("SampleStride = %d", got)
	}
	if got := SampleStride(100, 64); got != 1 {
		t.Errorf("few values must all be checked, got stride %d", got)
	}
	if got := SampleStride(1<<30, MaxRounds); got != (1<<30)/256 {
		t.Errorf("at least 256 samples, got stride %d", got)
	}
}

func TestBurnReportText(t *testing.T) {
	start, peak := 45, 71
	r := &BurnReport{Started: time.Unix(0, 0), Duration: "1h0m0s", GPUs: []BurnGPU{
		{Index: 0, UUID: "GPU-a", Name: "Test GPU", Verdict: VerdictPass, Passes: 10, MemoryMiB: 2048,
			Compared: 100, Sampled: 10, TempStartC: &start, TempPeakC: &peak, EarlyMs: 200, LateMs: 210, BusyPercent: 70},
		{Index: 1, UUID: "GPU-b", Verdict: VerdictSkipped, Detail: "no free memory"},
	}}
	text := r.Text()
	for _, want := range []string{
		"GPU-a", "PASS", "45C at start, 71C at peak", "(+5%)", "SKIPPED", "no free memory", "Result: PASS",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if r.Failed() {
		t.Error("a skipped GPU is not a failure")
	}
	r.GPUs[0].Verdict, r.GPUs[0].Wrong = VerdictFail, 3
	r.GPUs[0].First = &BurnMismatch{Pass: 2, Index: 7, First: 1, Second: 2, Want: 2}
	text = r.Text()
	if !r.Failed() || !strings.Contains(text, "Result: FAIL") || !strings.Contains(text, "pass 2, index 7") {
		t.Errorf("failed report:\n%s", text)
	}
}
