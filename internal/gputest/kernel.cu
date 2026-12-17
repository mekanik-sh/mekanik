// The known-answer kernel. Every element of out is a function of its index,
// the seed and the number of rounds only, so the CPU can compute the same
// value (see Expected in kernel.go) and any difference is the GPU's.
//
// kernel.ptx is generated from this file; see the go:generate line in kernel.go.

#define MIX1 0xbf58476d1ce4e5b9ULL
#define MIX2 0x94d049bb133111ebULL
#define STEP 0x9e3779b97f4a7c15ULL

extern "C" __attribute__((global)) void mekanik_fill(unsigned long long *out, unsigned long long n,
                                                      unsigned long long seed, unsigned int rounds) {
  unsigned long long i = (unsigned long long)__nvvm_read_ptx_sreg_ctaid_x() * __nvvm_read_ptx_sreg_ntid_x() +
                         __nvvm_read_ptx_sreg_tid_x();
  if (i >= n) {
    return;
  }
  unsigned long long x = seed + i * STEP;
  for (unsigned int r = 0; r < rounds; r++) {
    x ^= x >> 30;
    x *= MIX1;
    x ^= x >> 27;
    x *= MIX2;
    x ^= x >> 31;
    x += i;
  }
  out[i] = x;
}
