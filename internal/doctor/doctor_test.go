package doctor

import "testing"

const zen5 = `processor	: 0
vendor_id	: AuthenticAMD
model name	: AMD EPYC 9D25 128-Core Processor
flags		: fpu sse2 avx avx2 avx512f avx512dq avx512ifma avx512cd avx512bw avx512vl avx512_bf16 avx512vbmi avx512_vbmi2 avx512_vnni avx512_bitalg avx512_vpopcntdq

processor	: 1
model name	: something else
flags		: fpu
`

func TestParseCPUInfo(t *testing.T) {
	model, flags := parseCPUInfo(zen5)
	if model != "AMD EPYC 9D25 128-Core Processor" {
		t.Errorf("model = %q", model)
	}
	if !hasAVX512(flags) {
		t.Error("hasAVX512 = false for a CPU with F, CD, BW, DQ and VL")
	}
	want := "AVX2, AVX-512 (f cd bw dq vl vnni ifma vbmi vbmi2 bitalg vpopcntdq bf16)"
	if got := describeSIMD(flags); got != want {
		t.Errorf("describeSIMD = %q, want %q", got, want)
	}
}

func TestNoAVX512(t *testing.T) {
	_, flags := parseCPUInfo("flags : fpu sse2 avx avx2 avx512f\n")
	if hasAVX512(flags) {
		t.Error("hasAVX512 = true with only avx512f")
	}
	if got := describeSIMD(flags); got != "AVX2, AVX-512 (f)" {
		t.Errorf("describeSIMD = %q", got)
	}
	_, flags = parseCPUInfo("flags : fpu sse2 avx avx2\n")
	if got := describeSIMD(flags); got != "AVX2, no AVX-512" {
		t.Errorf("describeSIMD = %q", got)
	}
}
