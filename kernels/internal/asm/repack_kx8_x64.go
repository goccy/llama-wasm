package asm

import (
	"fmt"
	"strings"
)

// amd64 (AVX2 and AVX-512 VNNI) bodies of the K-quant 8x8 repack GEMV and
// GEMM (Q4_K, Q5_K, Q6_K). Every 64-bit lane is one column throughout,
// so nothing has to be reordered inside a block:
//
//	per 8-quant group  VPMADDUBSW against the broadcast activation quad,
//	                   summed in i16 over the sub-block (at most 15240,
//	                   31496 and 32004 for Q4_K, Q5_K and Q6_K)
//	per sub-block      VPMADDWD of those sums with the column's scale
//	                   (repeated over its lane), accumulated in i32;
//	                   VPDPWSSD does both in one instruction
//	per super-block    the two i32 of each lane are added, the mins (or
//	                   the -32 offset of Q6_K) subtracted, and the result
//	                   accumulated in f32
//
// The i32 sums of the four rows of a GEMM tile stay in registers for the
// whole block. An AVX-512 load covers all eight columns; AVX2 goes over
// the block once for columns 0..3 and once for 4..7. FastMath only.
//
// Layouts: see repack_q4k_a64.go and repack_q6k_a64.go.

// x64Kx8Layout is what the tile needs to know of a weight type.
type x64Kx8Layout struct {
	name       string
	lbl        string // GEMV label prefix; the GEMM adds an "m"
	blockBytes int
	quantMask  byte
	q6         bool
	kx         kx8Layout // Q4_K and Q5_K
}

var (
	x64Q4Kx8 = x64Kx8Layout{name: "q4_K", lbl: "gk", blockBytes: q4Kx8Layout.blockBytes, quantMask: 0x0f, kx: q4Kx8Layout}
	x64Q5Kx8 = x64Kx8Layout{name: "q5_K", lbl: "gk5", blockBytes: q5Kx8Layout.blockBytes, quantMask: 0x1f, kx: q5Kx8Layout}
	x64Q6Kx8 = x64Kx8Layout{name: "q6_K", lbl: "gk6", blockBytes: q6Kx8BlockBytes, quantMask: 0x3f, q6: true}
)

const (
	x64kx8Low  = 0 // 4 x 0x0f
	x64kx8Mask = 4 // 4 x quantMask
	x64kx8High = 8 // 4 x the quant's bits above the low four
	x64kx8Dup  = 16

	// Both frames start with the block-sum pairs (4 x 32) and end with the
	// variables of the outer loops: 0 weight base | 8 activation base of
	// the row group | 16 tile output | 24 column groups | 32 row groups
	// left | 40 bs bytes | 48 group stride | 56 column groups left. Between
	// them the AVX2 tile keeps the sums described there.
	x64Kx8VNNILoop  = 128
	x64Kx8VNNIFrame = x64Kx8VNNILoop + 64
	x64Kx8AVX2Loop  = 576
	x64Kx8AVX2Frame = x64Kx8AVX2Loop + 64
)

// x64Kx8Consts: the byte masks, and the VPSHUFB index repeating
// the low word of each quadword over it.
func x64Kx8Consts(quantMask byte) []byte {
	c := make([]byte, 32)
	for i := 0; i < 4; i++ {
		c[x64kx8Low+i] = 0x0f
		c[x64kx8Mask+i] = quantMask
		c[x64kx8High+i] = quantMask &^ 0x0f
	}
	for i := 0; i < 16; i++ {
		c[x64kx8Dup+i] = byte(i&^7 | i&1)
	}
	return c
}

// x64Kx8VNNITile emits the block loop of one tile of 4 activation rows
// (GEMM) or 1 (GEMV). On entry: SI = weight group, DX = activations, CX =
// nb. On exit Y24.. hold the rows' f32 results in column order. Clobbers
// R8..R13, AX, BX, DX.
//
//	Z0..Z3    i32 sums (the GEMV uses Z0 and Z1, one per sub-block of a
//	          pair, to break the dependency chain)
//	Y4..Y7    i32 mins/offset sums
//	Z8..Z15   i16 sums, low sub-block then high
//	Z16..Z18  packed quants, high bits, unpacked quants
//	Z19, Z20  activation quad, products
//	Z21, Z22  scales of the low and the high sub-block
//	Y23       mins (or scales) of two sub-blocks, interleaved
//	Y24..Y27  f32 accumulators
//	Z28..Z30  0x0f, the mask of a whole quant, the shuffle index
func x64Kx8VNNITile(w func(string, ...any), lbl string, rows int, L x64Kx8Layout) {
	gemm := rows == 4
	act, bsums, actBlock := x64Kx8Activations(gemm)
	// acc is the i32 accumulator of row r for sub-block `hi` of a pair.
	acc := func(r, hi int) int {
		if gemm {
			return r
		}
		return hi
	}
	accs := 4
	if !gemm {
		accs = 2
	}

	for r := 0; r < rows; r++ {
		w("\tVPXORD\tY%d, Y%d, Y%d", 24+r, 24+r, 24+r)
	}
	w("\tMOVQ\tCX, R8")
	w("\tMOVQ\tSI, R9")
	w("%sblk:", lbl)
	for i := 0; i < accs; i++ {
		w("\tVPXORD\tZ%d, Z%d, Z%d", i, i, i)
	}
	for r := 0; r < rows; r++ {
		w("\tVPXORD\tY%d, Y%d, Y%d", 4+r, 4+r, 4+r)
	}

	// dots emits one pair of sub-blocks: groups 8-quant groups, whose
	// packed low bits are at ql(k) and high bits at qh(k) with the bits of
	// the low sub-block at bit qhBit. gLo and gHi are the sub-blocks'
	// first activation groups. Scales in Z21 and Z22.
	dots := func(groups int, ql, qh func(k int) int, qhBit, gLo, gHi int) {
		highBits := 2
		if !L.q6 {
			highBits = 1
		}
		for k := 0; k < groups; k++ {
			w("\tVMOVDQU64\t%d(R9), Z16", ql(k))
			if qh != nil {
				w("\tVMOVDQU64\t%d(R9), Z17", qh(k))
			}
			for hi := 0; hi < 2; hi++ {
				if hi == 0 {
					w("\tVMOVDQA64\tZ16, Z18")
				} else {
					w("\tVPSRLW\t$4, Z16, Z18")
				}
				if qh != nil {
					// bring the high bits to bit 4, then take the low four
					// bits from Z18 and the rest from the shifted Z19
					bit := qhBit
					if hi == 1 {
						bit += highBits
						if L.q6 {
							bit = qhBit + 4
						}
					}
					src := 19
					switch {
					case bit < 4:
						w("\tVPSLLW\t$%d, Z17, Z19", 4-bit)
					case bit > 4:
						w("\tVPSRLW\t$%d, Z17, Z19", bit-4)
					default:
						src = 17
					}
					w("\tVPTERNLOGD\t$0xe4, Z28, Z%d, Z18", src)
				}
				w("\tVPANDD\tZ29, Z18, Z18")
				g := gLo + k
				if hi == 1 {
					g = gHi + k
				}
				for r := 0; r < rows; r++ {
					sum := 8 + 4*hi + r
					w("\tVPBROADCASTQ\t%d(DX), Z19", act(g, r))
					if k == 0 {
						w("\tVPMADDUBSW\tZ19, Z18, Z%d", sum)
						continue
					}
					w("\tVPMADDUBSW\tZ19, Z18, Z20")
					w("\tVPADDW\tZ20, Z%d, Z%d", sum, sum)
				}
			}
		}
		for hi := 0; hi < 2; hi++ {
			for r := 0; r < rows; r++ {
				w("\tVPDPWSSD\tZ%d, Z%d, Z%d", 21+hi, 8+4*hi+r, acc(r, hi))
			}
		}
	}

	if L.q6 {
		// offset sums: scales . block sums, two sub-blocks at a time
		for j := 0; j < 16; j += 2 {
			w("\tVMOVQ\t%d(R9), X20", q6Kx8ScalesOff+8*j)
			w("\tVMOVQ\t%d(R9), X23", q6Kx8ScalesOff+8*(j+1))
			w("\tVPUNPCKLBW\tX23, X20, X23")
			w("\tVPMOVSXBW\tX23, Y23")
			for r := 0; r < rows; r++ {
				w("\tVPDPWSSD.BCST\t%d(DX), Y23, Y%d", bsums(j, r), 4+r)
			}
		}
		for half := 0; half < 2; half++ {
			for sbk := 0; sbk < 4; sbk++ {
				j := 8*half + sbk
				for hi := 0; hi < 2; hi++ {
					w("\tVPMOVSXBQ\t%d(R9), Z%d", q6Kx8ScalesOff+8*(j+4*hi), 21+hi)
					w("\tVPSHUFB\tZ30, Z%d, Z%d", 21+hi, 21+hi)
				}
				qlBase := q6Kx8QlOff + 512*half + 128*sbk
				qhBase := q6Kx8QhOff + 256*half + 128*(sbk&1)
				dots(2, func(k int) int { return qlBase + 64*k }, func(k int) int { return qhBase + 64*k },
					sbk&2, 16*half+2*sbk, 16*half+2*sbk+8)
			}
		}
	} else {
		// sums of the 32-quant sub-blocks, a pair per chunk and row
		x64Kx8PairBsums(w, gemm, bsums)
		w("\tVPXORD\tZ0, Z0, Z0")
		for sb := 0; sb < 4; sb++ {
			for hi := 0; hi < 2; hi++ {
				x64Q4KScalesMins(w, "R9", L.kx.scalesOff+24*sb+12*hi)
				w("\tVMOVQ\tR13, X%d", 21+hi)
				w("\tVPMOVZXBQ\tX%d, Z%d", 21+hi, 21+hi)
				w("\tVPSHUFB\tZ30, Z%d, Z%d", 21+hi, 21+hi)
				w("\tVMOVQ\tR10, X%d", 23-3*hi) // X23, X20
			}
			w("\tVPUNPCKLBW\tX20, X23, X23")
			w("\tVPMOVZXBW\tX23, Y23")
			for r := 0; r < rows; r++ {
				w("\tVPDPWSSD.BCST\t%d(SP), Y23, Y%d", x64Kx8PairOff(gemm, sb, r), 4+r)
			}
			var qh func(int) int
			if L.kx.fifth {
				qh = func(k int) int { return L.kx.qhOff + 64*k }
			}
			dots(4, func(k int) int { return L.kx.qsOff + 256*sb + 64*k }, qh, 2*sb, 8*sb, 8*sb+4)
		}
	}

	// fold: f32[r] += (sum[r] - 32 * offset[r]) * d * yd[r], or
	// sum[r] * d * yd[r] - mins[r] * dmin * yd[r]
	if !gemm {
		w("\tVPADDD\tZ1, Z0, Z0")
	}
	w("\tVCVTPH2PS\t(R9), Y21")
	if !L.q6 {
		w("\tVCVTPH2PS\t16(R9), Y22")
	}
	for r := 0; r < rows; r++ {
		w("\tVPSRLQ\t$32, Z%d, Z20", r)
		w("\tVPADDD\tZ20, Z%d, Z20", r)
		w("\tVPMOVQD\tZ20, Y20")
		if L.q6 {
			w("\tVPSLLD\t$5, Y%d, Y%d", 4+r, 4+r)
			w("\tVPSUBD\tY%d, Y20, Y20", 4+r)
		}
		w("\tVCVTDQ2PS\tY20, Y20")
		w("\tVMULPS.BCST\t%d(DX), Y21, Y19", 4*r)
		w("\tVFMADD231PS\tY19, Y20, Y%d", 24+r)
		if !L.q6 {
			w("\tVCVTDQ2PS\tY%d, Y%d", 4+r, 4+r)
			w("\tVMULPS.BCST\t%d(DX), Y22, Y19", 4*r)
			w("\tVFNMADD231PS\tY19, Y%d, Y%d", 4+r, 24+r)
		}
	}
	w("\tADDQ\t$%d, R9", L.blockBytes)
	w("\tADDQ\t$%d, DX", actBlock)
	w("\tDECQ\tR8")
	w("\tJNZ\t%sblk", lbl)
}

// x64Kx8Kernel emits the GEMV (gemm false) or the GEMM of L under sym,
// for "avx512vnni" or "avx2".
func x64Kx8Kernel(sym, feature string, pool *ConstPool, wide, gemm bool, L x64Kx8Layout) string {
	var sb strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&sb, format+"\n", args...) }
	cSym := pool.addBlob(x64Kx8Consts(L.quantMask))
	vnni, loop := feature == "avx512vnni", x64Kx8AVX2Loop
	if vnni {
		loop = x64Kx8VNNILoop
	}
	lbl, rows, op := L.lbl, 1, "GEMV"
	if gemm {
		lbl, rows, op = L.lbl+"m", 4, "GEMM, four activation rows per weight unpack"
	}
	isa := "AVX2"
	if vnni {
		isa = "AVX-512 VNNI"
	}
	w("// %s: %s 8x8 repack %s (%s).", sym, L.name, op, isa)
	x64RepackPrologue(w, wide, gemm, lbl+"oob", L.blockBytes)
	w("\tTESTQ\tR11, R11")
	w("\tJZ\t%sdone", lbl)
	if gemm {
		w("\tTESTQ\tR12, R12")
		w("\tJZ\t%sdone", lbl)
	}
	w("\tTESTQ\tCX, CX")
	w("\tJZ\t%sdone", lbl)
	if vnni {
		w("\tVPBROADCASTD\t·%s+%d(SB), Z28", cSym, x64kx8Low)
		w("\tVPBROADCASTD\t·%s+%d(SB), Z29", cSym, x64kx8Mask)
		w("\tVBROADCASTI32X4\t·%s+%d(SB), Z30", cSym, x64kx8Dup)
	} else {
		w("\tVPBROADCASTD\t·%s+%d(SB), Y13", cSym, x64kx8Low)
		w("\tVPBROADCASTD\t·%s+%d(SB), Y14", cSym, x64kx8High)
		w("\tVBROADCASTI128\t·%s+%d(SB), Y15", cSym, x64kx8Dup)
	}
	w("\tMOVQ\tSI, %d(SP)", loop)
	w("\tMOVQ\tDX, %d(SP)", loop+8)
	w("\tMOVQ\tDI, %d(SP)", loop+16)
	w("\tMOVQ\tR11, %d(SP)", loop+24)
	if gemm {
		w("\tMOVQ\tR12, %d(SP)", loop+32)
		w("\tMOVQ\tR13, %d(SP)", loop+40)
	}
	w("\tMOVQ\tR10, %d(SP)", loop+48)
	w("%srows:", lbl)
	w("\tMOVQ\t%d(SP), SI", loop)
	w("\tMOVQ\t%d(SP), AX", loop+24)
	w("\tMOVQ\tAX, %d(SP)", loop+56)
	w("%scols:", lbl)
	w("\tMOVQ\t%d(SP), DX", loop+8)
	out := 0
	if vnni {
		out = 24
		x64Kx8VNNITile(w, lbl, rows, L)
	} else {
		x64Kx8AVX2Tile(w, lbl, rows, L)
	}
	w("\tMOVQ\t%d(SP), DI", loop+16)
	for r := 0; r < rows; r++ {
		w("\tVMOVUPS\tY%d, (DI)", out+r)
		if r < rows-1 {
			w("\tADDQ\t%d(SP), DI", loop+40)
		}
	}
	w("\tADDQ\t$32, %d(SP)", loop+16)
	w("\tADDQ\t%d(SP), SI", loop+48)
	w("\tDECQ\t%d(SP)", loop+56)
	w("\tJNZ\t%scols", lbl)
	if gemm {
		// next row group: the activations advance nb blocks, the tile
		// output moves back by the columns written and down four rows
		w("\tIMUL3Q\t$%d, CX, AX", q8Kx4BlockBytes)
		w("\tADDQ\tAX, %d(SP)", loop+8)
		w("\tMOVQ\t%d(SP), AX", loop+24)
		w("\tSHLQ\t$5, AX")
		w("\tSUBQ\tAX, %d(SP)", loop+16)
		w("\tMOVQ\t%d(SP), AX", loop+40)
		w("\tSHLQ\t$2, AX")
		w("\tADDQ\tAX, %d(SP)", loop+16)
		w("\tDECQ\t%d(SP)", loop+32)
		w("\tJNZ\t%srows", lbl)
	}
	w("%sdone:", lbl)
	w("\tVZEROUPPER")
	w("\tRET")
	w("%soob:", lbl)
	w("\tVZEROUPPER")
	w("\tJMP\tovr_oob")
	return sb.String()
}

// x64Kx8AVX2Tile is x64Kx8VNNITile for AVX2: the same arithmetic with
// VPMADDWD and VPADDD for VPDPWSSD, in two passes over the block for
// columns 0..3 and 4..7 so that the i32 sums of the four rows stay in
// registers. What does not depend on the pass (the scales and the
// mins/offset sums) is computed once, before them. The results are in
// Y0.. on exit.
//
// Registers of a pass: Y0..Y3 i32 sums, Y4..Y7 i16 sums, Y8 unpacked
// quants, Y9 activation quad and product, Y10 scales, Y11 high bits, Y13
// 0x0f, Y14 the mask of the high bits, Y15 the shuffle index.
func x64Kx8AVX2Tile(w func(string, ...any), lbl string, rows int, L x64Kx8Layout) {
	const (
		offsetSums = 128 // 4 x 8 x i32
		halfSums   = 256 // 4 x 8 x i32, columns 0..3
		scales     = 384 // 8 x 8 bytes (Q4_K and Q5_K)
		floats     = 448 // 4 x 8 x f32
	)
	act, bsums, actBlock := x64Kx8Activations(rows == 4)

	w("\tVXORPS\tY0, Y0, Y0")
	for r := 0; r < rows; r++ {
		w("\tVMOVUPS\tY0, %d(SP)", floats+32*r)
	}
	w("\tMOVQ\tCX, R8")
	w("\tMOVQ\tSI, R9")
	w("%sblk:", lbl)

	if !L.q6 {
		x64Kx8PairBsums(w, rows == 4, bsums)
	}
	for r := 0; r < rows; r++ {
		w("\tVPXOR\tY%d, Y%d, Y%d", r, r, r)
	}
	pairs := 4
	if L.q6 {
		pairs = 8
	}
	for p := 0; p < pairs; p++ {
		if L.q6 {
			w("\tVMOVQ\t%d(R9), X4", q6Kx8ScalesOff+16*p)
			w("\tVMOVQ\t%d(R9), X5", q6Kx8ScalesOff+16*p+8)
			w("\tVPUNPCKLBW\tX5, X4, X4")
			w("\tVPMOVSXBW\tX4, Y4")
		} else {
			for hi := 0; hi < 2; hi++ {
				x64Q4KScalesMins(w, "R9", L.kx.scalesOff+24*p+12*hi)
				w("\tMOVQ\tR13, %d(SP)", scales+16*p+8*hi)
				w("\tVMOVQ\tR10, X%d", 4+hi)
			}
			w("\tVPUNPCKLBW\tX5, X4, X4")
			w("\tVPMOVZXBW\tX4, Y4")
		}
		for r := 0; r < rows; r++ {
			if L.q6 {
				w("\tVPBROADCASTD\t%d(DX), Y5", bsums(2*p, r))
			} else {
				w("\tVPBROADCASTD\t%d(SP), Y5", x64Kx8PairOff(rows == 4, p, r))
			}
			w("\tVPMADDWD\tY5, Y4, Y5")
			w("\tVPADDD\tY5, Y%d, Y%d", r, r)
		}
	}
	for r := 0; r < rows; r++ {
		w("\tVMOVDQU\tY%d, %d(SP)", r, offsetSums+32*r)
	}

	// dots emits one sub-block of the pass: groups 8-quant groups whose low
	// bits are in the low (hi 0) or high nibbles at ql(k) and whose high
	// bits start at bit qhBit of qh(k); g is its first activation group.
	dots := func(groups, hi int, ql, qh func(k int) int, qhBit, g int) {
		for k := 0; k < groups; k++ {
			w("\tVMOVDQU\t%d(R9), Y8", ql(k))
			if hi == 1 {
				w("\tVPSRLW\t$4, Y8, Y8")
			}
			w("\tVPAND\tY13, Y8, Y8")
			if qh != nil {
				switch {
				case qhBit < 4:
					w("\tVPSLLW\t$%d, %d(R9), Y11", 4-qhBit, qh(k))
				case qhBit > 4:
					w("\tVPSRLW\t$%d, %d(R9), Y11", qhBit-4, qh(k))
				default:
					w("\tVMOVDQU\t%d(R9), Y11", qh(k))
				}
				w("\tVPAND\tY14, Y11, Y11")
				w("\tVPOR\tY11, Y8, Y8")
			}
			for r := 0; r < rows; r++ {
				w("\tVPBROADCASTQ\t%d(DX), Y9", act(g+k, r))
				if k == 0 {
					w("\tVPMADDUBSW\tY9, Y8, Y%d", 4+r)
					continue
				}
				w("\tVPMADDUBSW\tY9, Y8, Y9")
				w("\tVPADDW\tY9, Y%d, Y%d", 4+r, 4+r)
			}
		}
		for r := 0; r < rows; r++ {
			w("\tVPMADDWD\tY10, Y%d, Y%d", 4+r, 4+r)
			w("\tVPADDD\tY%d, Y%d, Y%d", 4+r, r, r)
		}
	}
	for ch := 0; ch < 2; ch++ {
		for r := 0; r < rows; r++ {
			w("\tVPXOR\tY%d, Y%d, Y%d", r, r, r)
		}
		for sb := 0; sb < pairs; sb++ {
			for hi := 0; hi < 2; hi++ {
				if L.q6 {
					half, sbk := sb/4, sb%4
					w("\tVPMOVSXBQ\t%d(R9), Y10", q6Kx8ScalesOff+8*(8*half+sbk+4*hi)+4*ch)
					w("\tVPSHUFB\tY15, Y10, Y10")
					ql := q6Kx8QlOff + 512*half + 128*sbk + 32*ch
					qh := q6Kx8QhOff + 256*half + 128*(sbk&1) + 32*ch
					dots(2, hi, func(k int) int { return ql + 64*k }, func(k int) int { return qh + 64*k },
						sbk&2+4*hi, 16*half+2*sbk+8*hi)
					continue
				}
				w("\tVPMOVZXBQ\t%d(SP), Y10", scales+16*sb+8*hi+4*ch)
				w("\tVPSHUFB\tY15, Y10, Y10")
				var qh func(int) int
				if L.kx.fifth {
					qh = func(k int) int { return L.kx.qhOff + 64*k + 32*ch }
				}
				dots(4, hi, func(k int) int { return L.kx.qsOff + 256*sb + 64*k + 32*ch }, qh, 2*sb+hi, 8*sb+4*hi)
			}
		}
		if ch == 0 {
			for r := 0; r < rows; r++ {
				w("\tVMOVDQU\tY%d, %d(SP)", r, halfSums+32*r)
			}
		}
	}

	// fold, as in the VNNI tile
	w("\tVCVTPH2PS\t(R9), Y10")
	if !L.q6 {
		w("\tVCVTPH2PS\t16(R9), Y11")
	}
	for r := 0; r < rows; r++ {
		w("\tVMOVDQU\t%d(SP), Y4", halfSums+32*r)
		w("\tVPHADDD\tY%d, Y4, Y4", r) // [c0 c1 c4 c5 | c2 c3 c6 c7]
		w("\tVPERMQ\t$0xd8, Y4, Y4")
		w("\tVMOVDQU\t%d(SP), Y5", offsetSums+32*r)
		if L.q6 {
			w("\tVPSLLD\t$5, Y5, Y5")
			w("\tVPSUBD\tY5, Y4, Y4")
		}
		w("\tVCVTDQ2PS\tY4, Y4")
		w("\tVBROADCASTSS\t%d(DX), Y8", 4*r)
		w("\tVMOVUPS\t%d(SP), Y6", floats+32*r)
		w("\tVMULPS\tY8, Y10, Y9")
		w("\tVFMADD231PS\tY9, Y4, Y6")
		if !L.q6 {
			w("\tVCVTDQ2PS\tY5, Y5")
			w("\tVMULPS\tY8, Y11, Y9")
			w("\tVFNMADD231PS\tY9, Y5, Y6")
		}
		w("\tVMOVUPS\tY6, %d(SP)", floats+32*r)
	}
	w("\tADDQ\t$%d, R9", L.blockBytes)
	w("\tADDQ\t$%d, DX", actBlock)
	w("\tDECQ\tR8")
	w("\tJNZ\t%sblk", lbl)
	for r := 0; r < rows; r++ {
		w("\tVMOVUPS\t%d(SP), Y%d", floats+32*r, r)
	}
}

// x64Kx8Activations describes the activations of a tile: act(g, r) is the
// offset of the 8 activations of row r at quant 8*g, bsums(j, r) that of
// its 16-quant block sum j (an even j is followed by j + 1).
func x64Kx8Activations(gemm bool) (act, bsums func(i, r int) int, blockBytes int) {
	if gemm {
		return func(g, r int) int { return q8Kx4QsOff + 32*g + 8*r },
			func(j, r int) int { return q8Kx4BsumsOff + 2*(16*(j/4)+4*r+j%4) },
			q8Kx4BlockBytes
	}
	return func(g, _ int) int { return 4 + 8*g },
		func(j, _ int) int { return 260 + 2*j },
		q8_KBlockBytes
}

// x64Kx8PairBsums adds the block sums up to the 32-quant sub-blocks of
// Q4_K and Q5_K on the frame, two i16 per chunk of 64 quants and row at
// x64Kx8PairOff. Clobbers Y0.
func x64Kx8PairBsums(w func(string, ...any), gemm bool, bsums func(j, r int) int) {
	if !gemm {
		w("\tVMOVDQU\t%d(DX), X0", bsums(0, 0))
		w("\tVPHADDW\t%d(DX), X0, X0", bsums(8, 0))
		w("\tVMOVDQU\tX0, (SP)")
		return
	}
	for sb := 0; sb < 4; sb++ {
		w("\tVMOVDQU\t%d(DX), Y0", bsums(4*sb, 0))
		w("\tVPHADDW\tY0, Y0, Y0")
		w("\tVMOVDQU\tY0, %d(SP)", 32*sb)
	}
}

func x64Kx8PairOff(gemm bool, sb, r int) int {
	if gemm {
		return 32*sb + 16*(r/2) + 4*(r%2)
	}
	return 4 * sb
}

// x64Q4KScalesMins decodes the 12 packed bytes at off(reg) into R13 =
// scales 0..3 | scales 4..7 << 32 and R10 = mins likewise (eight bytes
// each), through R12, R13, BX, R11 and AX. reg is left alone (the
// callers pass the weight block pointer in R9).
func x64Q4KScalesMins(w func(string, ...any), reg string, off int) {
	w("\tMOVL\t%d(%s), R12", off, reg)   // sm0
	w("\tMOVL\t%d(%s), R13", off+4, reg) // sm1
	w("\tMOVL\t%d(%s), BX", off+8, reg)  // sm2
	// mins: lo = sm1 & 0x3f3f3f3f; hi = ((sm2>>4)&0x0f0f0f0f) | (((sm1>>6)&0x03030303)<<4)
	w("\tMOVL\tR13, R10")
	w("\tANDL\t$0x3f3f3f3f, R10")
	w("\tMOVL\tBX, R11")
	w("\tSHRL\t$4, R11")
	w("\tANDL\t$0x0f0f0f0f, R11")
	w("\tMOVL\tR13, AX")
	w("\tSHRL\t$6, AX")
	w("\tANDL\t$0x03030303, AX")
	w("\tSHLL\t$4, AX")
	w("\tORL\tAX, R11")
	w("\tSHLQ\t$32, R11")
	w("\tORQ\tR11, R10")
	// scales: lo = sm0 & 0x3f3f3f3f; hi = (sm2 & 0x0f0f0f0f) | (((sm0>>6)&0x03030303)<<4)
	w("\tMOVL\tR12, R13")
	w("\tANDL\t$0x3f3f3f3f, R13")
	w("\tMOVL\tBX, R11")
	w("\tANDL\t$0x0f0f0f0f, R11")
	w("\tMOVL\tR12, AX")
	w("\tSHRL\t$6, AX")
	w("\tANDL\t$0x03030303, AX")
	w("\tSHLL\t$4, AX")
	w("\tORL\tAX, R11")
	w("\tSHLQ\t$32, R11")
	w("\tORQ\tR11, R13")
}

// x64RepackPrologue loads the repack GEMV/GEMM arguments, bounds-checks
// every buffer against the memory contract (R14 base, R15 size) and
// rebases the pointers: CX nb, R11 column groups, DI s, SI vx, DX vy,
// R10 the weight group stride (nb x weightBlockBytes); the GEMM also
// sets R12 row groups and R13 the output row stride in bytes.
func x64RepackPrologue(w func(string, ...any), wide bool, gemm bool, oob string, weightBlockBytes int) {
	argOff, _ := repackGemmArgs(wide)
	movArg := "MOVL"
	if wide {
		movArg = "MOVQ"
	}
	w("\tMOVLQSX\tl0+8(FP), CX")
	w("\tSHRQ\t$8, CX") // nb
	w("\tMOVLQZX\tl6+%d(FP), R11", argOff["l6"])
	w("\tSHRQ\t$3, R11") // column groups
	w("\t%s\tl1+%d(FP), DI", movArg, argOff["l1"])
	w("\t%s\tl3+%d(FP), SI", movArg, argOff["l3"])
	w("\t%s\tl4+%d(FP), DX", movArg, argOff["l4"])
	if gemm {
		w("\tMOVLQZX\tl5+%d(FP), R12", argOff["l5"])
		w("\tSHRQ\t$2, R12") // row groups
		w("\t%s\tl2+%d(FP), R13", movArg, argOff["l2"])
		w("\tSHLQ\t$2, R13") // bs bytes
		// s + (nr-1)*bs*4 + nc*4
		w("\tLEAQ\t(R12*4), AX")
		w("\tDECQ\tAX")
		w("\tIMULQ\tR13, AX")
		w("\tLEAQ\t(DI)(AX*1), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tCMPQ\tR15, AX")
		w("\tJCS\t%s", oob)
		w("\tIMUL3Q\t$%d, CX, AX", q8Kx4BlockBytes)
		w("\tIMULQ\tR12, AX")
		w("\tADDQ\tDX, AX")
		w("\tCMPQ\tR15, AX")
		w("\tJCS\t%s", oob)
	} else {
		w("\tLEAQ\t(DI)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX")
		w("\tLEAQ\t(AX)(R11*8), AX") // s + nc*4
		w("\tCMPQ\tR15, AX")
		w("\tJCS\t%s", oob)
		w("\tIMUL3Q\t$%d, CX, AX", q8_KBlockBytes)
		w("\tADDQ\tDX, AX")
		w("\tCMPQ\tR15, AX")
		w("\tJCS\t%s", oob)
	}
	w("\tIMUL3Q\t$%d, CX, AX", weightBlockBytes) // group stride
	w("\tMOVQ\tAX, R10")
	w("\tIMULQ\tR11, AX")
	w("\tADDQ\tSI, AX")
	w("\tCMPQ\tR15, AX")
	w("\tJCS\t%s", oob)
	w("\tADDQ\tR14, DI")
	w("\tADDQ\tR14, SI")
	w("\tADDQ\tR14, DX")
}
