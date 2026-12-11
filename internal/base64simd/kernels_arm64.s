//go:build arm64

#include "textflag.h"

DATA alphabet<>+0(SB)/8, $"ABCDEFGH"
DATA alphabet<>+8(SB)/8, $"IJKLMNOP"
DATA alphabet<>+16(SB)/8, $"QRSTUVWX"
DATA alphabet<>+24(SB)/8, $"YZabcdef"
DATA alphabet<>+32(SB)/8, $"ghijklmn"
DATA alphabet<>+40(SB)/8, $"opqrstuv"
DATA alphabet<>+48(SB)/8, $"wxyz0123"
DATA alphabet<>+56(SB)/8, $"456789+/"
GLOBL alphabet<>(SB), RODATA|NOPTR, $64

DATA lutHi<>+0(SB)/8, $0x0804080402011010
DATA lutHi<>+8(SB)/8, $0x1010101010101010
GLOBL lutHi<>(SB), RODATA|NOPTR, $16

DATA lutLo<>+0(SB)/8, $0x1111111111111115
DATA lutLo<>+8(SB)/8, $0x1a1b1b1b1a131111
GLOBL lutLo<>(SB), RODATA|NOPTR, $16

DATA lutRoll<>+0(SB)/8, $0xb9b9bfbf04131000
DATA lutRoll<>+8(SB)/8, $0x0000000000000000
GLOBL lutRoll<>(SB), RODATA|NOPTR, $16

// func encodeNEON(dst, src *byte, n int) int
// 每轮以 VLD3 读取 48 字节、经 4 寄存器 VTBL 查表后以 VST4 写出 64 字节
TEXT ·encodeNEON(SB), NOSPLIT, $0-32
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	MOVD $0, R3

	MOVD $alphabet<>(SB), R4
	VLD1 (R4), [V16.B16, V17.B16, V18.B16, V19.B16]
	MOVW $0x3f, R5
	VDUP R5, V20.B16

encLoop:
	CMP    $48, R2
	BLT    encDone
	VLD3.P 48(R1), [V0.B16, V1.B16, V2.B16]

	VUSHR $2, V0.B16, V4.B16
	VSHL  $4, V0.B16, V5.B16
	VUSHR $4, V1.B16, V8.B16
	VORR  V8.B16, V5.B16, V5.B16
	VAND  V20.B16, V5.B16, V5.B16

	VSHL  $2, V1.B16, V6.B16
	VUSHR $6, V2.B16, V8.B16
	VORR  V8.B16, V6.B16, V6.B16
	VAND  V20.B16, V6.B16, V6.B16

	VAND  V20.B16, V2.B16, V7.B16

	VTBL V4.B16, [V16.B16, V17.B16, V18.B16, V19.B16], V4.B16
	VTBL V5.B16, [V16.B16, V17.B16, V18.B16, V19.B16], V5.B16
	VTBL V6.B16, [V16.B16, V17.B16, V18.B16, V19.B16], V6.B16
	VTBL V7.B16, [V16.B16, V17.B16, V18.B16, V19.B16], V7.B16

	VST4.P [V4.B16, V5.B16, V6.B16, V7.B16], 64(R0)
	ADD    $48, R3
	SUB    $48, R2
	B      encLoop

encDone:
	MOVD R3, ret+24(FP)
	RET

// DECODE_LANE 校验并将 Vreg 中 16 字节标准 Base64 转为 6-bit 值，错误位累加到 V28
#define DECODE_LANE(Vreg) \
	VUSHR $4, Vreg.B16, V24.B16; \
	VAND  V20.B16, Vreg.B16, V25.B16; \
	VTBL  V25.B16, [V21.B16], V26.B16; \
	VTBL  V24.B16, [V22.B16], V27.B16; \
	VAND  V27.B16, V26.B16, V26.B16; \
	VORR  V26.B16, V28.B16, V28.B16; \
	VCMEQ V19.B16, Vreg.B16, V26.B16; \
	VADD  V26.B16, V24.B16, V24.B16; \
	VTBL  V24.B16, [V23.B16], V27.B16; \
	VADD  V27.B16, Vreg.B16, Vreg.B16

// func decodeNEON(dst, src *byte, n int) int
// 每轮以 VLD4 校验并解码 64 字节标准 Base64 为 48 字节，遇非法字符或填充立即停止
TEXT ·decodeNEON(SB), NOSPLIT, $0-32
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	MOVD $0, R3

	MOVW $0x2f, R4
	VDUP R4, V19.B16
	MOVW $0x0f, R4
	VDUP R4, V20.B16
	MOVD $lutLo<>(SB), R4
	VLD1 (R4), [V21.B16]
	MOVD $lutHi<>(SB), R4
	VLD1 (R4), [V22.B16]
	MOVD $lutRoll<>(SB), R4
	VLD1 (R4), [V23.B16]

decLoop:
	CMP    $64, R2
	BLT    decDone
	VLD4.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16]
	VEOR   V28.B16, V28.B16, V28.B16

	DECODE_LANE(V0)
	DECODE_LANE(V1)
	DECODE_LANE(V2)
	DECODE_LANE(V3)

	VMOV  V28.D[0], R5
	VMOV  V28.D[1], R6
	ORR   R6, R5, R5
	CBNZ  R5, decDone

	VSHL  $2, V0.B16, V4.B16
	VUSHR $4, V1.B16, V8.B16
	VORR  V8.B16, V4.B16, V4.B16

	VSHL  $4, V1.B16, V5.B16
	VUSHR $2, V2.B16, V8.B16
	VORR  V8.B16, V5.B16, V5.B16

	VSHL  $6, V2.B16, V6.B16
	VORR  V3.B16, V6.B16, V6.B16

	VST3.P [V4.B16, V5.B16, V6.B16], 48(R0)
	ADD    $64, R3
	SUB    $64, R2
	B      decLoop

decDone:
	MOVD R3, ret+24(FP)
	RET

// func validateNEON(src *byte, n int) int
// 按 16 字节块校验标准 Base64 正文字符集，全合法返回已校验字节数，发现非法字符返回 -1
TEXT ·validateNEON(SB), NOSPLIT, $0-24
	MOVD src+0(FP), R0
	MOVD n+8(FP), R1
	MOVD $0, R2

	MOVW $0x0f, R4
	VDUP R4, V20.B16
	MOVD $lutLo<>(SB), R4
	VLD1 (R4), [V21.B16]
	MOVD $lutHi<>(SB), R4
	VLD1 (R4), [V22.B16]
	VEOR V28.B16, V28.B16, V28.B16

valLoop:
	CMP    $16, R1
	BLT    valCheck
	VLD1.P 16(R0), [V0.B16]
	VUSHR  $4, V0.B16, V1.B16
	VAND   V20.B16, V0.B16, V2.B16
	VTBL   V2.B16, [V21.B16], V3.B16
	VTBL   V1.B16, [V22.B16], V4.B16
	VAND   V4.B16, V3.B16, V3.B16
	VORR   V3.B16, V28.B16, V28.B16
	ADD    $16, R2
	SUB    $16, R1
	B      valLoop

valCheck:
	VMOV  V28.D[0], R5
	VMOV  V28.D[1], R6
	ORR   R6, R5, R5
	CBZ   R5, valOK
	MOVD  $-1, R2

valOK:
	MOVD R2, ret+16(FP)
	RET

// func scanJSONSafeNEON(src *byte, n int) int
// 返回第一个 <0x20、>=0x80 或属于 " \ < > & 的字节偏移，全部安全返回 n
TEXT ·scanJSONSafeNEON(SB), NOSPLIT, $0-24
	MOVD src+0(FP), R0
	MOVD n+8(FP), R1
	MOVD $0, R2

	MOVW $0x20, R4
	VDUP R4, V16.B16
	MOVW $'"', R4
	VDUP R4, V17.B16
	MOVW $'\\', R4
	VDUP R4, V18.B16
	MOVW $'<', R4
	VDUP R4, V19.B16
	MOVW $'>', R4
	VDUP R4, V20.B16
	MOVW $'&', R4
	VDUP R4, V21.B16

scanLoop:
	SUB  R2, R1, R5
	CMP  $16, R5
	BLT  scanTail
	ADD  R2, R0, R6
	VLD1 (R6), [V0.B16]
	VCMGT V0.B16, V16.B16, V1.B16
	VCMEQ V17.B16, V0.B16, V2.B16
	VORR  V2.B16, V1.B16, V1.B16
	VCMEQ V18.B16, V0.B16, V2.B16
	VORR  V2.B16, V1.B16, V1.B16
	VCMEQ V19.B16, V0.B16, V2.B16
	VORR  V2.B16, V1.B16, V1.B16
	VCMEQ V20.B16, V0.B16, V2.B16
	VORR  V2.B16, V1.B16, V1.B16
	VCMEQ V21.B16, V0.B16, V2.B16
	VORR  V2.B16, V1.B16, V1.B16
	VMOV  V1.D[0], R7
	VMOV  V1.D[1], R8
	ORR   R8, R7, R7
	CBNZ  R7, scanTail
	ADD   $16, R2
	B     scanLoop

scanTail:
	CMP   R1, R2
	BGE   scanDone
	MOVBU (R0)(R2), R4
	CMP   $0x20, R4
	BLO   scanDone
	CMP   $0x80, R4
	BHS   scanDone
	CMP   $'"', R4
	BEQ   scanDone
	CMP   $'\\', R4
	BEQ   scanDone
	CMP   $'<', R4
	BEQ   scanDone
	CMP   $'>', R4
	BEQ   scanDone
	CMP   $'&', R4
	BEQ   scanDone
	ADD   $1, R2
	B     scanTail

scanDone:
	MOVD R2, ret+16(FP)
	RET
