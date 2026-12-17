// Package gputest is a known-answer test for GPUs: a small computation whose
// every output value the CPU can work out too. A GPU that reports no error
// but returns a different value is computing wrongly, which no counter or
// log line shows.
package gputest

import (
	_ "embed"
)

// The kernel is compiled once and checked in, so building Mekanik needs no
// GPU toolchain. Regenerate it after changing kernel.cu.
//
//go:generate clang++ -x cuda --cuda-device-only -nocudainc -nocudalib --cuda-gpu-arch=sm_60 -Xclang -target-feature -Xclang +ptx50 -O2 -S kernel.cu -o kernel.ptx

// PTX is the compiled kernel, as the NVIDIA driver loads it.
//
//go:embed kernel.ptx
var PTX []byte

// Entry is the kernel's name inside PTX.
const Entry = "mekanik_fill"

const (
	mix1 = 0xbf58476d1ce4e5b9
	mix2 = 0x94d049bb133111eb
	step = 0x9e3779b97f4a7c15
)

// Expected is the value the kernel must write at index i. It must stay the
// same computation as kernel.cu, line for line.
func Expected(i, seed uint64, rounds uint32) uint64 {
	x := seed + i*step
	for range rounds {
		x ^= x >> 30
		x *= mix1
		x ^= x >> 27
		x *= mix2
		x ^= x >> 31
		x += i
	}
	return x
}

// Mismatch is one wrong value.
type Mismatch struct {
	Index uint64 `json:"index"`
	Got   uint64 `json:"got"`
	Want  uint64 `json:"want"`
}

// Verify compares what the GPU returned with what it should have, and
// returns how many values are wrong and the first of them.
func Verify(got []uint64, seed uint64, rounds uint32) (int, *Mismatch) {
	wrong := 0
	var first *Mismatch
	for i, v := range got {
		if want := Expected(uint64(i), seed, rounds); v != want {
			if first == nil {
				first = &Mismatch{Index: uint64(i), Got: v, Want: want}
			}
			wrong++
		}
	}
	return wrong, first
}

// Status of one GPU's test.
const (
	StatusOK       = "ok"
	StatusMismatch = "mismatch"
	// StatusSkipped: the test could not get the memory it needs, which says
	// nothing about the GPU's health.
	StatusSkipped = "skipped"
	StatusError   = "error"
)

// GPUResult is the outcome for one GPU.
type GPUResult struct {
	Index      int       `json:"index"`
	UUID       string    `json:"uuid,omitempty"`
	Name       string    `json:"name,omitempty"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	Elements   uint64    `json:"elements,omitempty"`
	Mismatches int       `json:"mismatches,omitempty"`
	First      *Mismatch `json:"first,omitempty"`
	Millis     int64     `json:"millis,omitempty"`
}

// Report is what the gputest program prints.
type Report struct {
	// Error is set when the test could not run at all.
	Error string      `json:"error,omitempty"`
	GPUs  []GPUResult `json:"gpus"`
}
