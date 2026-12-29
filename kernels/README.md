# kernels — assembly bodies for the hot leaf functions

wasm2go lowers `llama.wasm` from the wasm itself. For a handful of leaf
compute kernels its lowering is still well short of what the CPU can
do, and this directory supplies those bodies by hand through wasm2go's
**assembly-override** mechanism (see `docs/asm-overrides.md` in
wasm2go): the wasm build exports each kernel under a `dbg_*` name (see
`patches/`), `asm/overrides.json` names the exports with their wasm
signatures, `asm/kernels.json` indexes them by role and tensor type
(embedded in the bundle as `base.AsmKernels`), and `asm/*.s` hold one
body per architecture and CPU feature level. wasm2go validates the manifest against the module,
wraps each body in its fixed ABI, dispatches on CPU features at run
time, and keeps its own lowering as the fallback.

The transpiler learns nothing about ggml from this: everything that
knows a block layout lives here.

## The boundary

A body must stay inside the wasm execution model:

- linear memory only, through the base and size wasm2go hands it, every
  range checked before use and a miss sent to `ovr_oob` (the module's
  out-of-bounds trap);
- no calls: no host imports, no other functions, no Go runtime;
- the same result as the wasm function, up to the rounding this
  project has accepted under wasm2go's fast-math option (fused
  multiply-add, accumulation order).

Overrides are a stop-gap, not a second backend. Every entry below is
expected to disappear once wasm2go can lower the kernel from the wasm;
the budget is the table, and adding to it needs the wasm2go issue that
would retire the addition.

| export | what | bodies | retire when wasm2go can… |
|---|---|---|---|
| `dbg_gemm_q8_0_4x4` | q8_0x4 repack GEMM (prompt matmul) | arm64 i8mm/dotprod, amd64 avx512vnni/avx2 | lower register-blocked int8 GEMM (SMMLA/VNNI) from the wasm loop |
| `dbg_gemv_q8_0_4x4` | q8_0x4 repack GEMV (decode matmul) | arm64 dotprod, amd64 avx512vnni/avx2 | hoist bounds checks and the f16 scale lookups out of the wasm GEMV loop |
| `dbg_simd_gemm_f32` | f32 micro-GEMM (flash-attention tiles) | arm64 neon, amd64 avx2 | fuse the f32 FMA tile loop |
| `dbg_vec_soft_max_f32` | soft_max row (exp + sum) | arm64 neon, amd64 avx2 | keep the SIMD exp loop in registers with hoisted bounds checks |
| `dbg_vec_swiglu_f32` | SwiGLU row | arm64 neon, amd64 avx2 | same as soft_max |
| `dbg_vec_dot_f16` | f16 dot (single-query attention K·Q) | arm64 neon, amd64 avx2 | lower the f16-table gather to FCVTL/VCVTPH2PS + FMA |
| `dbg_vec_mad_f16_f32` | f16-by-f32 multiply-add (attention V accumulate) | arm64 neon, amd64 avx2 | same as `dbg_vec_dot_f16` |
| `dbg_gemv_iq4_nl_8x8` | iq4_nl_8x8 repack GEMV (IQ4_NL decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx2 | the q4_0 body with the nibbles looked up in kvalues_iq4nl (TBL signed / VPSHUFB table+127 with 127 x block sums folded out) |
| `dbg_gemm_iq4_nl_8x8` | iq4_nl_8x8 x q8_0x4 repack GEMM (IQ4_NL prompt matmul) | arm64 i8mm, amd64 avx2 | the q4_0 tile with the kvalues lookup |
| `dbg_gemv_q4_0_8x8` | q4_0_8x8 repack GEMV (Q4_0 decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx2 | the q5_0 body without fifth bits, -8 folded through the block sum |
| `dbg_gemm_q4_0_8x8` | q4_0_8x8 x q8_0x4 repack GEMM (Q4_0 prompt matmul) | arm64 i8mm, amd64 avx2 | the q5_0 tile without fifth bits |
| `dbg_gemv_q5_0_8x8` | q5_0_8x8 repack GEMV (Q5_0 decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx2 | SDOT/VPMADDUBSW over the eight interleaved rows, fifth bits expanded with TBL/VPSHUFB, -16 folded through the block sum |
| `dbg_gemm_q5_0_8x8` | q5_0_8x8 x q8_0x4 repack GEMM (Q5_0 prompt matmul; native x86 reaches a GEMM here through llamafile sgemm) | arm64 i8mm, amd64 avx2 | SMMLA 2x2 tiles / four activation rows per unpacked run |
| `dbg_quantize_mat_q8_0_4x8` | f32 rows -> block_q8_0x4 (the 8-wide repack GEMMs' activation quantizer; ggml has only a scalar body, the wasm patch adds a SIMD one that rounds to nearest even like `quantize_row_q8_0`, which feeds the same tensors' GEMV path) | arm64 neon, amd64 avx2 | FMAXV amax, FCVTNS quants |
| `dbg_quantize_mat_q8_K_4x8` | f32 rows -> block_q8_Kx4 (the repack GEMM's activation quantizer; scalar in every ggml build) | arm64 neon, amd64 avx2 | FMAXV/FMINV max, FCVTNS quants, ADDV chunk sums |
| `dbg_gemv_q4_K_8x8` | q4_K_8x8 repack GEMV (Q4_K decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx512vnni/avx2 | lower the 8-row nibble dot to SDOT/VPMADDUBSW with the 6-bit scales decoded once per block |
| `dbg_gemm_q4_K_8x8` | q4_K_8x8 x q8_Kx4 repack GEMM (Q4_K prompt matmul) | arm64 i8mm, amd64 avx512vnni/avx2 | register-blocked 8x4 int8 tile (SMMLA / VPMADDUBSW) with the block sums folded in as a bias |
| `dbg_gemv_q5_K_8x8` | q5_K_8x8 repack GEMV (Q5_K decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx512vnni/avx2 | the q4_K body with the fifth bit of every quant merged from qh |
| `dbg_gemm_q5_K_8x8` | q5_K_8x8 x q8_Kx4 repack GEMM (Q5_K prompt matmul) | arm64 i8mm, amd64 avx512vnni/avx2 | the q4_K tile with the fifth bits merged from qh |
| `dbg_gemv_q6_K_8x8` | q6_K_8x8 repack GEMV (Q6_K decode matmul, rows a multiple of 8) | arm64 dotprod, amd64 avx512vnni/avx2 | 6-bit quants rebuilt unsigned from ql nibbles and qh bit pairs, SDOT/VPMADDUBSW over the eight interleaved rows, i8 sub-block scales as i32 lane multiplies, -32 folded through the block sums |
| `dbg_gemm_q6_K_8x8` | q6_K_8x8 x q8_Kx4 repack GEMM (Q6_K prompt matmul) | arm64 i8mm, amd64 avx512vnni/avx2 | SMMLA 2x2 tiles over centred quants / four activation rows per 6-bit unpack with the block sums folded in as a bias |
| `dbg_vec_dot_iq4_nl_q8_0` | iq4_nl x q8_0 dot (IQ4_NL rows that are not repacked) | arm64 dotprod, amd64 avx2 | TBL / VPSHUFB through the signed kvalues table, then SDOT / the sign-trick pair dot |
| `dbg_vec_dot_q5_1_q8_1` | q5_1 x q8_1 dot (Q5_1 rows) | arm64 dotprod, amd64 avx2 | the q5_0 dot on unsigned quants plus the block min term m * s |
| `dbg_vec_dot_q4_1_q8_1` | q4_1 x q8_1 dot (Q4_1 rows) | arm64 dotprod, amd64 avx2 | nibbles unsigned, SDOT / VPMADDUBSW, plus the block min term |
| `dbg_vec_dot_q5_0_q8_0` | q5_0 x q8_0 dot (the matmul of tensors K-quants cannot cover, e.g. Qwen2.5-0.5B's 896-wide rows) | arm64 dotprod, amd64 avx2 | lower the fifth-bit gather + i16 dot pairs to CMTST/SDOT |
| `dbg_gemv_mxfp4_8x8`, `dbg_gemm_mxfp4_8x8` | MXFP4 8x8 repack GEMV/GEMM (block_mxfp4x8: E8M0 column scales, fp4 nibbles through kvalues_fp4) | arm64 dotprod / i8mm, amd64 avx2 | the iq4_nl x8 bodies with the fp4 table and the E8M0 decode (2^(e-128), denormal below e = 2) as the column scales |
| `dbg_vec_dot_mxfp4_q8_0` | mxfp4 x q8_0 dot (MXFP4 rows the backend does not repack) | arm64 dotprod, amd64 avx2 | the iq4_nl dot with the fp4 table and an E8M0 scale |
| `dbg_vec_dot_iq4_xs_q8_K` | iq4_xs x q8_K dot (IQ4_XS rows: 256-quant super-blocks, 6-bit sub-block scales) | arm64 dotprod, amd64 avx2 | kvalues lookup + SDOT/VPMADDUBSW per sub-block, the 6-bit scales as i32 lane multiplies |
| `dbg_vec_dot_iq3_xxs_q8_K`, `dbg_vec_dot_iq3_s_q8_K` | iq3_xxs / iq3_s x q8_K dots (3-bit codebooks: u32 grid entries, 7-bit sign codes or sign bytes, integer sub-block scales) | arm64 dotprod, amd64 avx2 | grid words gathered through general registers, signs as +-1 bytes (keven table / TBL+CMTST), SDOT per sub-block, scales as i32 lane multiplies |
| `dbg_vec_dot_iq2_xxs_q8_K`, `dbg_vec_dot_iq2_xs_q8_K`, `dbg_vec_dot_iq2_s_q8_K` | iq2 family x q8_K dots (2-bit codebooks: u64 grid entries by 8/9/10-bit index, one or two scales per sub-block) | arm64 dotprod, amd64 avx2 | u64 gathers, +-1 sign bytes, SDOT per 16 quants |
| `dbg_vec_dot_iq1_s_q8_K`, `dbg_vec_dot_iq1_m_q8_K` | iq1 family x q8_K dots (1-bit codebook: ternary u64 grid entries, +-1 delta per group / sub-block, 3-bit scales) | arm64 dotprod, amd64 avx2 | u64 gathers, the delta as bsums (iq1_s) or an SDOT against +-1 bytes (iq1_m), two i32 totals combined as sumi + 0.125 * delta |
| `dbg_vec_dot_tq1_0_q8_K`, `dbg_vec_dot_tq2_0_q8_K` | ternary x q8_K dots (base-3 digits five per byte / 2-bit fields) | arm64 dotprod, amd64 avx2 | digits as byte multiply + two threshold compares, planes shifted out, SDOT |
| `dbg_vec_dot_q1_0_q8_0`, `dbg_vec_dot_q2_0_q8_0` | binary / 2-bit x q8_0 dots (four / two activation blocks per weight block, each with its own scale) | arm64 dotprod, amd64 avx2 | sign bits or 2-bit fields spread to bytes (TBL/CMTST, TBL/USHL), SDOT per activation block |
| `dbg_vec_dot_nvfp4_q8_0` | nvfp4 x q8_0 dot (fp4 nibbles, UE4M3 scale per 16 quants) | arm64 dotprod, amd64 avx2 | kvalues TBL, UE4M3 through an f32 table, SDOT per sub-block |
| `dbg_vec_dot_q4_0_q8_0` | q4_0 x q8_0 dot (the per-row path of a Q4_0 tensor the backend does not repack, e.g. a shared token embedding used as the output projection) | arm64 dotprod, amd64 avx2 | lower the nibble unpack + i16 dot pairs to SDOT |
| `dbg_vec_dot_q8_0_q8_0` | q8_0 x q8_0 dot (same role for Q8_0 tensors) | arm64 dotprod, amd64 avx2 | lower the i16 dot pairs to SDOT |
| `dbg_vec_dot_q5_K_q8_K` | q5_K x q8_K dot (Q5_K rows that are not repacked; 2x2 tile for nrc 2) | arm64 dotprod, amd64 avx2 | the q4_K dot with the fifth bit of every quant merged from qh |
| `dbg_vec_dot_q2_K_q8_K` | q2_K x q8_K dot (Q2_K rows) | arm64 dotprod, amd64 avx2 | 2-bit fields shifted out of 32-byte loads, SDOT/VPMADDUBSW per 16-quant sub-block, nibble scales as lane multiplies, mins through the block sums |
| `dbg_vec_dot_q3_K_q8_K` | q3_K x q8_K dot (Q3_K rows) | arm64 dotprod, amd64 avx2 | quants rebuilt unsigned (2-bit field + hmask bit), 6-bit scales unpacked and centred, -4 folded through the block sums |
| `dbg_vec_dot_q4_K_q8_K` | q4_K x q8_K dot (Q4_K_M matmul, rows not a multiple of 8) | arm64 dotprod, amd64 avx2 | lower the packed 6-bit scale unpack and the nibble dot pairs to SDOT with by-element scaling |
| `dbg_vec_dot_q6_K_q8_K` | q6_K x q8_K dot (Q4_K_M's q6_K tensors) | arm64 dotprod, amd64 avx2 | same as `dbg_vec_dot_q4_K_q8_K` |
| `dbg_flash_attn_kv_f16` | single-query flash-attention KV loop (F16 K/V: K.Q dot, online softmax, V accumulate) | arm64 fhm, arm64 neon, amd64 avx2 | fhm: blocks of eight positions, FMLAL K.Q, one vectorized expf per block, V accumulated in f16 registers (the native NEON path's VKQ16); neon/avx2: keep the per-position loop in registers (no per-position calls, an inline expf) |

## Layout

- `internal/asm/` — the generators (Go code that emits the assembly)
  and their tests. Each kernel has a numeric test against a float64
  reference over every length class it handles (vector body, tails,
  empty), executed on the host when it has the feature and assembled
  and linked everywhere.
- `cmd/genkernels/` — writes `asm/*.s`, `asm/overrides.json` and `asm/kernels.json`.
- `asm/` — the generated, checked-in output the build consumes
  (`WASM2GO_ASM_OVERRIDES` in the Makefile).

Regenerate after changing a generator:

```
cd kernels && go run ./cmd/genkernels -out asm
```

and run the tests:

```
cd kernels && go test ./...
```

## Verifying against the C bodies

The float references above say a body computes what *we* think the
format means. They do not say it still computes what llama.cpp computes:
a submodule bump can change a repacked block layout, an activation
quantizer or a fold order without touching the export's signature, and
the override would keep running the old arithmetic on new data. The
differential gate closes that gap. When `llama.wasm` is available, every
gate also replays each kernel call on the C body it replaces — the
`dbg_*` export of the wasm, compiled from the pinned llama.cpp commit,
run under node by `scripts/kernel-diff.js` — with the same memory image
and arguments, and compares the two images: byte for byte outside the
declared outputs, to a per-family tolerance inside them (exact for the
activation quantizers). The tolerances and the differences measured
against them are documented in `internal/asm/wasmref_test.go`.

Run it before pushing any change to `kernels/`, `patches/` or the
submodule:

```
make verify-kernels
```

This rebuilds `llama.wasm` incrementally (`make wasm-build`: patches
re-applied, only changed sources recompiled — about a minute after a
patch or bridge change, seconds otherwise; it needs one full `make wasm`
first for the recorded build plan) and runs the gates with
`-require-llama-wasm`, which fails when the wasm or node is missing and
when any export with a body for the host architecture was not compared.
Plain `go test ./...` skips the replay when there is no `llama.wasm`, so
the unit gates stay self-contained. CI runs the same command on arm64 and
amd64 (the `kernel-diff` job) with the `llama.wasm` its build job
produced.

The end-to-end check — the override bodies against wasm2go's own
lowering of the same exports — is go-llama's test suite against a bundle
built from this tree (its wikitext-2 perplexity parity and native-parity
tests), which runs before every release.
