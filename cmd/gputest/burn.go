package main

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/mekanik-sh/mekanik/internal/gputest"
)

// chunkValues is how much of each buffer is read back and checked at a time,
// so the test needs the same host memory however much GPU memory it covers.
const chunkValues = 1 << 23 // 64 MiB

type burnOptions struct {
	duration    time.Duration
	memoryMiB   uint64
	keepFreeMiB uint64
	launch      time.Duration
	injectFault bool
}

// temperature reads a GPU's temperature through the driver's NVML library,
// or reports false. The burn-in runs without it.
type temperature struct {
	deviceByUUID func(uuid string, device *uintptr) int32
	read         func(device uintptr, sensor int32, celsius *uint32) int32
}

func loadTemperature() *temperature {
	lib, err := purego.Dlopen("libnvidia-ml.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	t := &temperature{}
	var initNVML func() int32
	for name, fn := range map[string]any{
		"nvmlInit_v2": &initNVML, "nvmlDeviceGetHandleByUUID": &t.deviceByUUID, "nvmlDeviceGetTemperature": &t.read,
	} {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return nil
		}
		purego.RegisterFunc(fn, sym)
	}
	if initNVML() != 0 {
		return nil
	}
	return t
}

func (t *temperature) of(uuid string) (int, bool) {
	if t == nil || uuid == "" {
		return 0, false
	}
	var device uintptr
	if t.deviceByUUID(uuid, &device) != 0 {
		return 0, false
	}
	var celsius uint32
	if t.read(device, 0, &celsius) != 0 {
		return 0, false
	}
	return int(celsius), true
}

// burnIn loads every GPU at once for the duration and reports on each.
func burnIn(count int, opts burnOptions) *gputest.BurnReport {
	report := &gputest.BurnReport{Started: time.Now(), GPUs: make([]gputest.BurnGPU, count)}
	temps := loadTemperature()
	deadline := report.Started.Add(opts.duration)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			// A CUDA context belongs to the thread that made it. The thread
			// is not unlocked, so it ends with this goroutine.
			runtime.LockOSThread()
			report.GPUs[i] = burnGPU(i, opts, deadline, temps)
		})
	}
	wg.Wait()
	report.Duration = time.Since(report.Started).Round(time.Second).String()
	return report
}

type burner struct {
	res      *gputest.BurnGPU
	function uintptr
	a, b     uint64
	values   uint64
	hostA    []uint64
	hostB    []uint64
}

func burnGPU(index int, opts burnOptions, deadline time.Time, temps *temperature) gputest.BurnGPU {
	res := gputest.BurnGPU{Index: index, Verdict: gputest.VerdictFail}
	fail := func(what string, rc int32) gputest.BurnGPU {
		res.Detail = fmt.Sprintf("%s failed with CUDA error %d", what, rc)
		if rc == cudaOutOfMemory && res.Passes == 0 {
			res.Verdict, res.Detail = gputest.VerdictSkipped, what+": the GPU is out of memory"
		}
		return res
	}
	device, uuid, name, rc := describe(index)
	if rc != 0 {
		return fail("cuDeviceGet", rc)
	}
	res.UUID, res.Name = uuid, name

	var ctx uintptr
	if rc := cuCtxCreate(&ctx, 0, device); rc != 0 {
		return fail("creating a context", rc)
	}
	defer cuCtxDestroy(ctx)
	var free, total uintptr
	if rc := cuMemGetInfo(&free, &total); rc != 0 {
		return fail("cuMemGetInfo", rc)
	}
	// Default: four fifths of what is free beyond the reserve.
	spare := uint64(0)
	if uint64(free) > opts.keepFreeMiB<<20 {
		spare = uint64(free) - opts.keepFreeMiB<<20
	}
	want := spare / 5 * 4
	if opts.memoryMiB > 0 {
		want = min(opts.memoryMiB<<20, spare)
	}
	values := want / 2 / 8 / blockSize * blockSize // per buffer
	if values < 1<<20 {
		res.Verdict = gputest.VerdictSkipped
		res.Detail = fmt.Sprintf("%d MiB free, too little to test while leaving %d MiB", free>>20, opts.keepFreeMiB)
		return res
	}
	res.MemoryMiB = values * 16 >> 20

	image := append(append([]byte{}, gputest.PTX...), 0)
	var module uintptr
	if rc := cuModuleLoadData(&module, &image[0]); rc != 0 {
		return fail("loading the kernel", rc)
	}
	defer cuModuleUnload(module)
	w := &burner{res: &res, values: values}
	if rc := cuModuleGetFunction(&w.function, module, gputest.Entry); rc != 0 {
		return fail("finding the kernel", rc)
	}
	if rc := cuMemAlloc(&w.a, uintptr(values*8)); rc != 0 {
		return fail("allocating GPU memory", rc)
	}
	defer cuMemFree(w.a)
	if rc := cuMemAlloc(&w.b, uintptr(values*8)); rc != 0 {
		return fail("allocating GPU memory", rc)
	}
	defer cuMemFree(w.b)
	chunk := min(values, chunkValues)
	w.hostA, w.hostB = make([]uint64, chunk), make([]uint64, chunk)

	// One short computation shows how fast this GPU is; the rounds are then
	// set so each computation takes about opts.launch.
	took, rc := w.compute(w.a, 1, gputest.MinRounds)
	if rc != 0 {
		return fail("running the kernel", rc)
	}
	res.Rounds = gputest.TuneRounds(gputest.MinRounds, took, opts.launch)
	stride := gputest.SampleStride(values, res.Rounds)

	if c, ok := temps.of(uuid); ok {
		res.TempStartC, res.TempPeakC = &c, new(c)
	}
	var times []time.Duration
	var busy time.Duration
	started := time.Now()
	seed := uint64(started.UnixNano())
	for res.Passes == 0 || time.Now().Before(deadline) {
		seed++
		res.Passes++
		tookA, rc := w.compute(w.a, seed, res.Rounds)
		if rc != 0 {
			return fail(fmt.Sprintf("pass %d: running the kernel", res.Passes), rc)
		}
		tookB, rc := w.compute(w.b, seed, res.Rounds)
		if rc != 0 {
			return fail(fmt.Sprintf("pass %d: running the kernel", res.Passes), rc)
		}
		// Read now: the GPU cools while its results are checked.
		if c, ok := temps.of(uuid); ok && res.TempPeakC != nil && c > *res.TempPeakC {
			res.TempPeakC = &c
		}
		busy += tookA + tookB
		times = append(times, (tookA+tookB)/2)
		if rc := w.check(seed, stride, opts.injectFault && res.Passes == 1); rc != 0 {
			return fail(fmt.Sprintf("pass %d: reading the result back", res.Passes), rc)
		}
	}
	res.EarlyMs, res.LateMs = earlyAndLate(times)
	if wall := time.Since(started); wall > 0 {
		res.BusyPercent = int(100 * busy / wall)
	}
	if res.Wrong > 0 {
		res.Detail = fmt.Sprintf("returned %d wrong value(s)", res.Wrong)
		return res
	}
	res.Verdict = gputest.VerdictPass
	return res
}

// compute fills one buffer and waits for it.
func (w *burner) compute(buffer, seed uint64, rounds uint32) (time.Duration, int32) {
	n := w.values
	params := [4]unsafe.Pointer{
		unsafe.Pointer(&buffer), unsafe.Pointer(&n), unsafe.Pointer(&seed), unsafe.Pointer(&rounds),
	}
	start := time.Now()
	grid := uint32(n / blockSize)
	if rc := cuLaunchKernel(w.function, grid, 1, 1, blockSize, 1, 1, 0, 0, unsafe.Pointer(&params[0]), nil); rc != 0 {
		return 0, rc
	}
	rc := cuCtxSynchronize()
	runtime.KeepAlive(&params)
	return time.Since(start), rc
}

// check reads both buffers back a chunk at a time and compares them.
func (w *burner) check(seed, stride uint64, inject bool) int32 {
	for base := uint64(0); base < w.values; base += chunkValues {
		n := min(uint64(chunkValues), w.values-base)
		a, b := w.hostA[:n], w.hostB[:n]
		if rc := cuMemcpyDtoH(unsafe.Pointer(&a[0]), w.a+base*8, uintptr(n*8)); rc != 0 {
			return rc
		}
		if rc := cuMemcpyDtoH(unsafe.Pointer(&b[0]), w.b+base*8, uintptr(n*8)); rc != 0 {
			return rc
		}
		if inject && base == 0 {
			a[n/2+1] ^= 1 << 17
		}
		wrong, sampled, first := gputest.CompareChunk(a, b, base, seed, w.res.Rounds, stride, w.res.Passes)
		w.res.Compared += n
		w.res.Sampled += sampled
		w.res.Wrong += wrong
		if w.res.First == nil {
			w.res.First = first
		}
	}
	return 0
}

// earlyAndLate averages the first and the last tenth of the computations.
func earlyAndLate(times []time.Duration) (float64, float64) {
	if len(times) == 0 {
		return 0, 0
	}
	n := max(len(times)/10, 1)
	mean := func(part []time.Duration) float64 {
		var sum time.Duration
		for _, t := range part {
			sum += t
		}
		return float64(sum.Microseconds()) / 1000 / float64(len(part))
	}
	return mean(times[:n]), mean(times[len(times)-n:])
}
