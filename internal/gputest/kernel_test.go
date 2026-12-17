package gputest

import (
	"bytes"
	"testing"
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
