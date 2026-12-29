package asm

import "testing"

// TestX64Kx8KernelGate runs the AVX2 and AVX-512 VNNI bodies of the
// K-quant 8x8 repack GEMV and GEMM.
func TestX64Kx8KernelGate(t *testing.T) {
	_, argBytes := repackGemmArgs(true)
	for _, tc := range []struct {
		run, src, test string
		layout         x64Kx8Layout
	}{
		{"TestGem[vm]Q4K", q4Kx8RunSrc + q4Kx8Decls, q4Kx8RunTest, x64Q4Kx8},
		{"TestGem[vm]Q5K", q4Kx8RunSrc + q5Kx8RunSrc + q6Kx8Decls, q5Kx8RunTest, x64Q5Kx8},
		{"TestGem[vm]Q6K", q4Kx8RunSrc + q6Kx8RunSrc + q6Kx8Decls, q6Kx8RunTest, x64Q6Kx8},
	} {
		for _, isa := range []struct {
			feature string
			frame   int
		}{{"avx2", x64Kx8AVX2Frame}, {"avx512vnni", x64Kx8VNNIFrame}} {
			t.Run(tc.layout.name+"/"+isa.feature, func(t *testing.T) {
				var asm string
				for _, sym := range []string{"GemvKernel", "GemmKernel"} {
					pool := NewConstPool(sym + "_")
					asm += wrap("amd64", sym, isa.frame, argBytes, isa.feature,
						x64Kx8Kernel(sym, isa.feature, pool, true, sym == "GemmKernel", tc.layout)+"\n"+pool.Emit())
				}
				run := tc.run
				if isa.feature == "avx512vnni" && !hostHasVNNI(t) {
					t.Log("no AVX-512 VNNI on this host: assemble and link only")
					run = "^$"
				}
				dir := t.TempDir()
				writeRunTree(t, dir, "quantrun", "amd64", asm, quantRunCommon+kQuantRunSrc+tc.src, tc.test,
					"GemvKernel", "dbg_gemv_"+tc.layout.name+"_8x8", "GemmKernel", "dbg_gemm_"+tc.layout.name+"_8x8")
				runAmd64Gate(t, dir, ".", run, asm)
			})
		}
	}
}
