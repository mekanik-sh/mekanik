// gputest runs a known-answer computation on every NVIDIA GPU and checks the
// result on the CPU. It prints a JSON report and exits 0 when no GPU returned
// a wrong value, 1 when one did or its test failed, 2 when the test could
// not run at all.
//
// It talks to the driver's own library (libcuda.so.1), so it needs nothing
// installed beyond the NVIDIA driver. The node agent runs it on the host.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/mekanik-sh/mekanik/internal/gputest"
)

const (
	cudaOutOfMemory = 2
	blockSize       = 256
)

// The parts of the CUDA driver API the test uses.
var (
	cuInit              func(flags uint32) int32
	cuDeviceGetCount    func(count *int32) int32
	cuDeviceGet         func(device *int32, ordinal int32) int32
	cuDeviceGetName     func(name *byte, length int32, device int32) int32
	cuDeviceGetUUID     func(uuid *[16]byte, device int32) int32
	cuCtxCreate         func(ctx *uintptr, flags uint32, device int32) int32
	cuCtxDestroy        func(ctx uintptr) int32
	cuCtxSynchronize    func() int32
	cuMemGetInfo        func(free, total *uintptr) int32
	cuModuleLoadData    func(module *uintptr, image *byte) int32
	cuModuleUnload      func(module uintptr) int32
	cuModuleGetFunction func(function *uintptr, module uintptr, name string) int32
	cuMemAlloc          func(ptr *uint64, bytes uintptr) int32
	cuMemFree           func(ptr uint64) int32
	cuMemsetD8          func(ptr uint64, value uint8, bytes uintptr) int32
	cuMemcpyDtoH        func(dst unsafe.Pointer, src uint64, bytes uintptr) int32
	cuLaunchKernel      func(function uintptr, gridX, gridY, gridZ, blockX, blockY, blockZ, sharedMem uint32,
		stream uintptr, params unsafe.Pointer, extra unsafe.Pointer) int32
)

type options struct {
	elements    uint64
	rounds      uint
	seed        uint64
	keepFreeMiB uint64
	injectFault bool
}

func main() {
	opts := options{}
	library := flag.String("library", "libcuda.so.1", "the NVIDIA driver's CUDA library")
	flag.Uint64Var(&opts.elements, "elements", 1<<22, "values computed per GPU; each takes 8 bytes of GPU memory")
	flag.UintVar(&opts.rounds, "rounds", 64, "mixing rounds per value")
	flag.Uint64Var(&opts.seed, "seed", 0, "seed; 0 picks one from the clock")
	flag.Uint64Var(&opts.keepFreeMiB, "keep-free-mib", 256, "skip a GPU rather than leave it less free memory than this")
	flag.BoolVar(&opts.injectFault, "inject-fault", false,
		"flip one bit of the result before checking it, to prove a wrong answer is caught")
	flag.Parse()
	if opts.seed == 0 {
		opts.seed = uint64(time.Now().UnixNano())
	}

	// A CUDA context belongs to the thread that made it.
	runtime.LockOSThread()
	report := gputest.Report{GPUs: []gputest.GPUResult{}}
	code := 0
	if err := load(*library); err != nil {
		report.Error, code = err.Error(), 2
	} else if n, err := deviceCount(); err != nil {
		report.Error, code = err.Error(), 2
	} else {
		for i := range n {
			res := testGPU(i, opts)
			if res.Status == gputest.StatusMismatch || res.Status == gputest.StatusError {
				code = 1
			}
			report.GPUs = append(report.GPUs, res)
		}
	}
	out, _ := json.Marshal(report)
	fmt.Println(string(out))
	os.Exit(code)
}

func load(library string) error {
	lib, err := purego.Dlopen(library, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("loading %s: %w", library, err)
	}
	for name, fn := range map[string]any{
		"cuInit": &cuInit, "cuDeviceGetCount": &cuDeviceGetCount, "cuDeviceGet": &cuDeviceGet,
		"cuDeviceGetName": &cuDeviceGetName, "cuDeviceGetUuid": &cuDeviceGetUUID,
		"cuCtxCreate_v2": &cuCtxCreate, "cuCtxDestroy_v2": &cuCtxDestroy, "cuCtxSynchronize": &cuCtxSynchronize,
		"cuMemGetInfo_v2": &cuMemGetInfo, "cuModuleLoadData": &cuModuleLoadData, "cuModuleUnload": &cuModuleUnload,
		"cuModuleGetFunction": &cuModuleGetFunction, "cuMemAlloc_v2": &cuMemAlloc, "cuMemFree_v2": &cuMemFree,
		"cuMemsetD8_v2": &cuMemsetD8, "cuMemcpyDtoH_v2": &cuMemcpyDtoH, "cuLaunchKernel": &cuLaunchKernel,
	} {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return fmt.Errorf("%s has no %s: %w", library, name, err)
		}
		purego.RegisterFunc(fn, sym)
	}
	return nil
}

func deviceCount() (int, error) {
	if rc := cuInit(0); rc != 0 {
		return 0, fmt.Errorf("cuInit failed with CUDA error %d", rc)
	}
	var n int32
	if rc := cuDeviceGetCount(&n); rc != 0 {
		return 0, fmt.Errorf("cuDeviceGetCount failed with CUDA error %d", rc)
	}
	return int(n), nil
}

func testGPU(index int, opts options) gputest.GPUResult {
	res := gputest.GPUResult{Index: index, Status: gputest.StatusError}
	fail := func(what string, rc int32) gputest.GPUResult {
		res.Detail = fmt.Sprintf("%s failed with CUDA error %d", what, rc)
		if rc == cudaOutOfMemory {
			res.Status, res.Detail = gputest.StatusSkipped, what+": the GPU is out of memory"
		}
		return res
	}
	var device int32
	if rc := cuDeviceGet(&device, int32(index)); rc != 0 {
		return fail("cuDeviceGet", rc)
	}
	var uuid [16]byte
	if rc := cuDeviceGetUUID(&uuid, device); rc == 0 {
		res.UUID = fmt.Sprintf("GPU-%x-%x-%x-%x-%x", uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16])
	}
	name := make([]byte, 96)
	if rc := cuDeviceGetName(&name[0], int32(len(name)), device); rc == 0 {
		for i, b := range name {
			if b == 0 {
				res.Name = string(name[:i])
				break
			}
		}
	}

	var ctx uintptr
	if rc := cuCtxCreate(&ctx, 0, device); rc != 0 {
		return fail("creating a context", rc)
	}
	defer cuCtxDestroy(ctx)

	size := uintptr(opts.elements * 8)
	var free, total uintptr
	if rc := cuMemGetInfo(&free, &total); rc != 0 {
		return fail("cuMemGetInfo", rc)
	}
	if need := uint64(size) + opts.keepFreeMiB<<20; uint64(free) < need {
		res.Status = gputest.StatusSkipped
		res.Detail = fmt.Sprintf("%d MiB free, the test wants %d MiB left over after its %d MiB",
			free>>20, opts.keepFreeMiB, size>>20)
		return res
	}

	image := append(append([]byte{}, gputest.PTX...), 0)
	var module, function uintptr
	if rc := cuModuleLoadData(&module, &image[0]); rc != 0 {
		return fail("loading the kernel", rc)
	}
	defer cuModuleUnload(module)
	if rc := cuModuleGetFunction(&function, module, gputest.Entry); rc != 0 {
		return fail("finding the kernel", rc)
	}
	var buffer uint64
	if rc := cuMemAlloc(&buffer, size); rc != 0 {
		return fail("allocating GPU memory", rc)
	}
	defer cuMemFree(buffer)
	// Start from known contents, so a kernel that wrote nothing is caught too.
	if rc := cuMemsetD8(buffer, 0, size); rc != 0 {
		return fail("clearing GPU memory", rc)
	}

	n, seed, rounds := opts.elements, opts.seed, uint32(opts.rounds)
	params := [4]unsafe.Pointer{
		unsafe.Pointer(&buffer), unsafe.Pointer(&n), unsafe.Pointer(&seed), unsafe.Pointer(&rounds),
	}
	grid := uint32((opts.elements + blockSize - 1) / blockSize)
	start := time.Now()
	if rc := cuLaunchKernel(function, grid, 1, 1, blockSize, 1, 1, 0, 0, unsafe.Pointer(&params[0]), nil); rc != 0 {
		return fail("launching the kernel", rc)
	}
	if rc := cuCtxSynchronize(); rc != 0 {
		return fail("running the kernel", rc)
	}
	res.Millis = time.Since(start).Milliseconds()
	runtime.KeepAlive(&params)

	got := make([]uint64, opts.elements)
	if rc := cuMemcpyDtoH(unsafe.Pointer(&got[0]), buffer, size); rc != 0 {
		return fail("reading the result back", rc)
	}
	if opts.injectFault {
		got[len(got)/2] ^= 1 << 17
	}
	res.Elements = opts.elements
	res.Mismatches, res.First = gputest.Verify(got, opts.seed, rounds)
	res.Status = gputest.StatusOK
	if res.Mismatches > 0 {
		res.Status = gputest.StatusMismatch
		res.Detail = fmt.Sprintf("%d of %d values are wrong; first at index %d: got %#x, want %#x",
			res.Mismatches, opts.elements, res.First.Index, res.First.Got, res.First.Want)
	}
	return res
}
