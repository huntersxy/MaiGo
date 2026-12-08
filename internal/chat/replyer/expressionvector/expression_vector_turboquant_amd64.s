//go:build amd64

#include "textflag.h"

// Read eight packed bytes. Decode the two nibbles into two YMM
// accumulands via byte-shuffling the binary16 codebook.
#define DECODE_TQ4(ptr, even, odd) \
	VMOVQ (ptr), X0; \
	VPAND X15, X0, X1; \
	VPSRLW $4, X0, X2; \
	VPAND X15, X2, X2; \
	VPSHUFB X1, X13, X3; \
	VPSHUFB X1, X14, X4; \
	VPUNPCKLBW X4, X3, X3; \
	VCVTPH2PS X3, even; \
	VPSHUFB X2, X13, X3; \
	VPSHUFB X2, X14, X4; \
	VPUNPCKLBW X4, X3, X3; \
	VCVTPH2PS X3, odd

#define INIT_TQ4 \
	VMOVDQU (R8), X13; \
	VMOVDQU 16(R8), X14; \
	MOVL $0x0f0f0f0f, R9; \
	VMOVD R9, X15; \
	VPSHUFD $0, X15, X15; \
	VXORPS Y9, Y9, Y9; \
	VXORPS Y10, Y10, Y10

#define REDUCE_TQ4 \
	VADDPS Y10, Y9, Y9; \
	VEXTRACTF128 $1, Y9, X10; \
	VADDPS X10, X9, X9; \
	VHADDPS X9, X9, X9; \
	VHADDPS X9, X9, X9; \
	VZEROUPPER

TEXT ·dotExpressionTQ4QueryAVX2(SB), NOSPLIT, $0-44
	MOVQ packed+0(FP), AX
	MOVQ evens+8(FP), BX
	MOVQ odds+16(FP), DX
	MOVQ table+24(FP), R8
	MOVQ n+32(FP), CX
	INIT_TQ4
queryLoop:
	DECODE_TQ4(AX, Y5, Y6)
	VFMADD231PS (BX), Y5, Y9
	VFMADD231PS (DX), Y6, Y10
	ADDQ $8, AX
	ADDQ $32, BX
	ADDQ $32, DX
	SUBQ $8, CX
	JNZ queryLoop
	REDUCE_TQ4
	VMOVSS X9, ret+40(FP)
	RET

TEXT ·dotExpressionTQ4RowsAVX2(SB), NOSPLIT, $0-36
	MOVQ a+0(FP), AX
	MOVQ b+8(FP), BX
	MOVQ table+16(FP), R8
	MOVQ n+24(FP), CX
	INIT_TQ4
rowsLoop:
	DECODE_TQ4(AX, Y5, Y6)
	DECODE_TQ4(BX, Y7, Y8)
	VFMADD231PS Y5, Y7, Y9
	VFMADD231PS Y6, Y8, Y10
	ADDQ $8, AX
	ADDQ $8, BX
	SUBQ $8, CX
	JNZ rowsLoop
	REDUCE_TQ4
	VMOVSS X9, ret+32(FP)
	RET
