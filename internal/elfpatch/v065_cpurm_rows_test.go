// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// addSyntheticV065CPURM emits self-contained synthetic ELF functions covering
// every v0.6.5 CPU-RM patch row for the requested layout (layoutR580,
// layoutR62070, or layoutR62073).
func addSyntheticV065CPURM(b *relBuilder, layout synthConsumerLayout) {
	le := binary.LittleEndian
	b.padText(16)
	isR620 := layout != layoutR580

	textSecSym := b.addSym(synthSym{name: "", bind: elf.STB_LOCAL, typ: elf.STT_SECTION, shndx: 1})
	nvlogSym := b.addUndef("_nv_v065_nvlog")
	assertSym := b.addUndef("_nv_v065_assert")
	memsetSym := b.addUndef("_nv_v065_portMemSet")
	thunkSym := b.addUndef("__x86_indirect_thunk_rax")
	osSchedSym := b.addUndef("os_schedule")
	helperSym := b.addUndef("_nv_v065_helper")

	// Tiny intra-.text helper targets for direct rel32 calls.
	emitStubFn := func(name string, body []byte) uint32 {
		b.padText(16)
		off := b.addText(body)
		return b.addFunc(name, off, len(body))
	}
	retStub := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0x31, 0xc0, 0xc3}
	acqLockSym := emitStubFn("_nv_v065_rmDeviceGpuLocksAcquire", retStub)
	relLockSym := emitStubFn("_nv_v065_rmDeviceGpuLocksRelease", retStub)
	spinAcqSym := emitStubFn("_nv_v065_portSyncSpinlockAcquire", retStub)
	spinRelSym := emitStubFn("_nv_v065_portSyncSpinlockRelease", retStub)
	grpAcqSym := emitStubFn("_nv_v065_rmGpuGroupLockAcquire", retStub)
	grpRelSym := emitStubFn("_nv_v065_rmGpuGroupLockRelease", retStub)
	kcrTargetSym := emitStubFn("_nv_v065_kchangrpRemoveChannel", retStub)
	listHeadSym := emitStubFn("_nv_v065_listHead", retStub)
	listCountSym := emitStubFn("_nv_v065_listCount", retStub)
	listTailSym := emitStubFn("_nv_v065_listTail", retStub)
	listAppendSym := emitStubFn("_nv_v065_listAppend", retStub)
	entrySizeSym := emitStubFn("_nv_v065_kfifoRunlistGetEntrySize", []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xb8, 0x10, 0x00, 0x00, 0x00, 0xc3})

	// Internal .text helper functions referenced via STT_SECTION .text+addend.
	b.padText(16)
	fhdTargetOff := b.addText(retStub)
	b.addFunc("_nv_v065_kchannelFreeHalData", fhdTargetOff, len(retStub))

	b.padText(16)
	freeMapTargetOff := b.addText(retStub)
	b.addFunc("_nv_v065_freeRmApertureMap", freeMapTargetOff, len(retStub))

	// 9-byte os_schedule thunk: endbr64; jmp os_schedule.
	b.padText(16)
	osSchedThunkOff := b.addText([]byte{0xf3, 0x0f, 0x1e, 0xfa, 0xe9, 0, 0, 0, 0})
	b.addRelaText(uint64(osSchedThunkOff+5), elf.R_X86_64_PC32, osSchedSym, -4)
	osSchedThunkSym := b.addFunc("_nv_v065_osScheduleThunk", osSchedThunkOff, 9)

	// ---- Rows 1 & 2: kchannel-cleanup-lock & kchannel-changrp-remove-lock ----
	{
		b.padText(16)
		gpuReg := byte(0xff)
		if isR620 {
			gpuReg = 0xe7
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		// rmDeviceGpuLocksAcquire
		acqOff := len(f)
		f = append(f, 0xba, 0x03, 0x00, 0x08, 0x00, 0x31, 0xf6, 0x4c, 0x89, gpuReg, 0xe8, 0, 0, 0, 0)
		// portMemSet(0x18), portMemSet(0x0c) + surviving NVLOG tag
		f = append(f, 0xba, 0x18, 0x00, 0x00, 0x00, 0xba, 0x0c, 0x00, 0x00, 0x00, 0xbf, 0xb8, 0xde, 0x23, 0x0e)
		// portMemSet(0x20) cleanup anchor
		m20Off := len(f)
		f = append(f, 0xba, 0x20, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x45, 0x85, 0xf6, 0x0f, 0x84, 0, 0, 0, 0)
		// test %r13b, %r13b; jne kcrBlk
		kcrBrOff := len(f)
		f = append(f, 0x45, 0x84, 0xed, 0x0f, 0x85, 0, 0, 0, 0)
		// _kchannelFreeHalData call
		f = append(f, 0x4c, 0x89, gpuReg)
		fhdOff := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x90)
		// rmDeviceGpuLocksRelease + jmp cleanup
		relLabelOff := len(f)
		f = append(f, 0x31, 0xd2, 0x31, 0xf6, 0x4c, 0x89, gpuReg, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		// kcrBlk
		kcrBlkOff := len(f)
		f = append(f, 0x48, 0x8b, 0x75, 0x40, 0x4c, 0x89, gpuReg)
		kcrCallOff := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0xc3)
		le.PutUint32(f[kcrBrOff+5:kcrBrOff+9], uint32(int32(kcrBlkOff-(kcrBrOff+9))))

		// 6-byte conditional branches for the two cave pairs (including blk1's
		// own incoming jcc on Pair 2's 46+46 block, matching real binaries).
		b2Br1Off := len(f)
		f = append(f, 0x0f, 0x85, 0, 0, 0, 0)
		b1Br2Off := len(f)
		f = append(f, 0x0f, 0x85, 0, 0, 0, 0)
		b2Br2Off := len(f)
		f = append(f, 0x0f, 0x85, 0, 0, 0, 0)

		// Pad function size above 0x1800 before cold blocks.
		for len(f) < 0x1800 {
			f = append(f, 0x90)
		}

		type coldRel struct {
			off int
			sym uint32
		}
		var coldRels []coldRel

		append46 := func() int {
			start := len(f)
			f = append(f, 0x89, 0xc2, 0xbe, 0x00, 0x10, 0x10, 0x01,
				0xbf, 0xb8, 0xde, 0x23, 0x0e, 0x31, 0xc0, 0xe8, 0, 0, 0, 0,
				0x44, 0x89, 0xef, 0xbe, 0x10, 0x01, 0x00, 0x00, 0x45, 0x89, 0xee,
				0xe8, 0, 0, 0, 0, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9, 0, 0, 0, 0)
			le.PutUint32(f[start+42:start+46], uint32(int32(relLabelOff-(start+46))))
			coldRels = append(coldRels, coldRel{start + 15, nvlogSym}, coldRel{start + 31, assertSym})
			return start
		}
		append54 := func(imm uint32) int {
			start := len(f)
			f = append(f, 0xba)
			f = le.AppendUint32(f, imm)
			f = append(f, 0xbe, 0x00, 0x10, 0x20, 0x01,
				0xbf, 0xb8, 0xde, 0x23, 0x0e, 0x31, 0xc0, 0xe8, 0, 0, 0, 0,
				0xbe, 0x20, 0x01, 0x00, 0x00, 0xbf)
			f = le.AppendUint32(f, imm)
			f = append(f, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x41, 0xbe)
			f = le.AppendUint32(f, imm)
			f = append(f, 0xe9, 0, 0, 0, 0)
			le.PutUint32(f[start+50:start+54], uint32(int32(relLabelOff-(start+54))))
			coldRels = append(coldRels, coldRel{start + 18, nvlogSym}, coldRel{start + 39, assertSym})
			return start
		}

		// Pair 1 (for kchannel-cleanup-lock): 46 + 54.
		_ = append46()
		p1B := append54(0x31)
		le.PutUint32(f[b2Br1Off+2:b2Br1Off+6], uint32(int32(p1B-(b2Br1Off+6))))

		// Separator NOP so pair 1 and pair 2 are distinct.
		f = append(f, 0x90)

		// Pair 2 (for kchannel-changrp-remove-lock): 46 + 46.
		p2A := append46()
		p2B := append46()
		le.PutUint32(f[b1Br2Off+2:b1Br2Off+6], uint32(int32(p2A-(b1Br2Off+6))))
		le.PutUint32(f[b2Br2Off+2:b2Br2Off+6], uint32(int32(p2B-(b2Br2Off+6))))

		f = append(f, 0xc3)

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+acqOff+11), elf.R_X86_64_PC32, acqLockSym, -4)
		b.addRelaText(uint64(fnOff+m20Off+6), elf.R_X86_64_PC32, memsetSym, -4)
		b.addRelaText(uint64(fnOff+fhdOff+1), elf.R_X86_64_PC32, textSecSym, int64(fhdTargetOff)-4)
		b.addRelaText(uint64(fnOff+relLabelOff+8), elf.R_X86_64_PC32, relLockSym, -4)
		b.addRelaText(uint64(fnOff+kcrCallOff+1), elf.R_X86_64_PC32, kcrTargetSym, -4)
		for _, cr := range coldRels {
			b.addRelaText(uint64(fnOff+cr.off), elf.R_X86_64_PC32, cr.sym, -4)
		}
		b.addFunc("_nv_v065_kchannelConstruct_IMPL", fnOff, len(f))
	}

	// ---- Row 3: vbar2-cachedmaplist-guard ----
	{
		b.padText(16)
		listReg := byte(0xff)
		gpuReg := byte(0xef)
		evictOff := uint32(0x7c68)
		if isR620 {
			listReg = 0xef
			gpuReg = 0xf7
			evictOff = 0x7df0
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		retNullOff := len(f)
		f = append(f, 0x5b, 0x4c, 0x89, 0xe8, 0xc3)
		afterFreeOff := len(f)
		f = append(f, 0x90, 0x90)
		for len(f) < 0x100 {
			f = append(f, 0x90)
		}
		// Loop head: mov listReg,%rdi; call listHead
		lhCallOff := len(f) + 3
		f = append(f, 0x4c, 0x89, listReg, 0xe8, 0, 0, 0, 0)
		siteOff := len(f)
		// Stock 14B site at :651
		f = append(f, 0x48, 0x83, 0x78, 0x10, 0x00, 0x48, 0x89, 0xc2, 0x0f, 0x84, 0, 0, 0, 0)
		// +14..+45: addl $1, evict(%rbx); mov $3,%ecx; mov %rbx,%rsi; mov gpuReg,%rdi; call freeMap; mov listReg,%rdi; call listCount; test %eax,%eax; jne loop_head
		f = append(f, 0x83, 0x83)
		f = le.AppendUint32(f, evictOff)
		f = append(f, 0x01, 0xb9, 0x03, 0x00, 0x00, 0x00, 0x48, 0x89, 0xde, 0x4c, 0x89, gpuReg)
		fm1Off := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x4c, 0x89, listReg)
		lcOff := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x85, 0xc0, 0x75, 0xc7)
		f = append(f, 0x90, 0x90)

		// ehFailVA + laSite + jmp retNullVA
		var ehRelaOff, laRelaOff int
		if isR620 {
			ehRelaOff = len(f) + 13
			f = append(f, 0x48, 0x8b, 0x7d, 0x08, 0x48, 0x8b, 0x75, 0x30, 0x48, 0x8b, 0x47, 0x18, 0xe8, 0, 0, 0, 0)
			laRelaOff = len(f) + 11
			f = append(f, 0x48, 0x8b, 0x7d, 0x10, 0x4c, 0x89, 0xee, 0x45, 0x31, 0xed, 0xe8, 0, 0, 0, 0)
		} else {
			ehRelaOff = len(f) + 16
			f = append(f, 0x48, 0x8b, 0x7d, 0x10, 0x48, 0x8b, 0x75, 0x50, 0x45, 0x31, 0xff, 0x48, 0x8b, 0x47, 0x10, 0xe8, 0, 0, 0, 0)
			laRelaOff = len(f) + 8
			f = append(f, 0x48, 0x8b, 0x7d, 0x08, 0x4c, 0x89, 0xf6, 0xe8, 0, 0, 0, 0)
		}
		f = append(f, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[len(f)-4:], uint32(int32(retNullOff-len(f))))

		// tailBlk (39B + 1B or 9B align NOP)
		tailOff := len(f)
		f = append(f, 0x83, 0x83)
		f = le.AppendUint32(f, evictOff)
		f = append(f, 0x01, 0x4c, 0x89, listReg, 0xe8, 0, 0, 0, 0,
			0xb9, 0x03, 0x00, 0x00, 0x00, 0x48, 0x89, 0xde, 0x4c, 0x89, gpuReg, 0x48, 0x89, 0xc2,
			0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[tailOff+35:tailOff+39], uint32(int32(afterFreeOff-(tailOff+39))))
		if isR620 {
			f = append(f, 0x90)
		} else {
			f = append(f, 0x66, 0x0f, 0x1f, 0x84, 0, 0, 0, 0, 0)
		}

		// cold (40B)
		coldOff := len(f)
		le.PutUint32(f[siteOff+10:siteOff+14], uint32(int32(coldOff-(siteOff+14))))
		f = append(f, 0x48, 0x89, 0x45, 0x18,
			0xbe, 0x00, 0x00, 0x8b, 0x02,
			0xbf, 0x45, 0x27, 0x7c, 0x0e,
			0x31, 0xc0, 0xe8, 0, 0, 0, 0,
			0xbf, 0x8b, 0x02, 0x00, 0x00,
			0xe8, 0, 0, 0, 0,
			0x48, 0x8b, 0x55, 0x18,
			0xe9, 0, 0, 0, 0)
		le.PutUint32(f[coldOff+36:coldOff+40], uint32(int32((siteOff+14)-(coldOff+40))))
		for len(f) < 0x320 {
			f = append(f, 0x90)
		}
		f = append(f, 0xc3)

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+lhCallOff+1), elf.R_X86_64_PC32, listHeadSym, -4)
		b.addRelaText(uint64(fnOff+fm1Off+1), elf.R_X86_64_PC32, textSecSym, int64(freeMapTargetOff)-4)
		b.addRelaText(uint64(fnOff+lcOff+1), elf.R_X86_64_PC32, listCountSym, -4)
		b.addRelaText(uint64(fnOff+ehRelaOff), elf.R_X86_64_PC32, thunkSym, -4)
		b.addRelaText(uint64(fnOff+laRelaOff), elf.R_X86_64_PC32, listAppendSym, -4)
		b.addRelaText(uint64(fnOff+tailOff+11), elf.R_X86_64_PC32, listTailSym, -4)
		b.addRelaText(uint64(fnOff+tailOff+30), elf.R_X86_64_PC32, textSecSym, int64(freeMapTargetOff)-4)
		b.addRelaText(uint64(fnOff+coldOff+17), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+coldOff+27), elf.R_X86_64_PC32, assertSym, -4)
		b.addFunc("_nv_v065_kbusMapBar2ApertureCached", fnOff, len(f))
	}

	// ---- Row 4: vbar2-cpu-invis-eheap-leak ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0xbf, 0x45, 0x27, 0x7c, 0x0e, 0xbe, 0x6d, 0x72, 0x76, 0x6e)
		f = append(f, 0x45, 0x85, 0xc0, 0x74, 0x20)
		freeOff := len(f)
		f = append(f, 0x49, 0x8b, 0x47, 0x10)
		for len(f) < freeOff+0x20 {
			f = append(f, 0x90)
		}
		epiOff := len(f)
		f = append(f, 0x5b, 0xc3)
		f = append(f, 0x41, 0xb8, 0x1a, 0x00, 0x00, 0x00, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[len(f)-4:], uint32(int32(epiOff-len(f))))
		fnOff := b.addText(f)
		b.addFunc("_nv_v065_kbusMapCpuInvisibleBar2Aperture", fnOff, len(f))
	}

	// ---- Row 5: vidmem-copy-lock-leak (R620-only) ----
	if isR620 {
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0xbf, 0xc2, 0xfd, 0x6e, 0x0e)
		acqOff := len(f)
		f = append(f, 0xba, 0x00, 0x20, 0x00, 0x00, 0x31, 0xf6, 0x4c, 0x89, 0xe7, 0xe8, 0, 0, 0, 0, 0xc6, 0x45, 0x10, 0x01)
		f = append(f, 0x83, 0xf8, 0x02, 0x0f, 0x84, 0, 0, 0, 0)
		defOff := len(f)
		// 38B stock def block with 2 relas + NVLOG tag bf c2 fd 6e 0e
		f = append(f, 0xbe, 0x00, 0x00, 0x01, 0x01,
			0xbf, 0xc2, 0xfd, 0x6e, 0x0e,
			0x31, 0xc0, 0xe8, 0, 0, 0, 0,
			0xbf, 0x01, 0x01, 0x00, 0x00,
			0xe8, 0, 0, 0, 0,
			0xc6, 0x45, 0x2c, 0x00,
			0xc7, 0x45, 0x28, 0x1f, 0x00, 0x00, 0x00)
		mergeOff := len(f)
		f = append(f, 0x48, 0xc7, 0x45, 0x10, 0, 0, 0, 0, 0x45, 0x31, 0xed, 0x31, 0xdb, 0xc6, 0x45, 0x6b, 0x00)
		relBrOff := len(f)
		f = append(f, 0x80, 0x7d, 0x10, 0x00, 0x0f, 0x85, 0, 0, 0, 0)
		j1AncOff := len(f)
		f = append(f, 0x83, 0xf8, 0x56, 0x0f, 0x94, 0xc1, 0x85, 0xc0, 0x0f, 0x94, 0xc2, 0x08, 0xd1, 0x88, 0x4d, 0x2c, 0x0f, 0x84, 0, 0, 0, 0)
		j2Off := len(f)
		f = append(f, 0x44, 0x89, 0x6d, 0x28, 0xc6, 0x45, 0x2c, 0x00, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[j2Off+9:j2Off+13], uint32(int32(mergeOff-(j2Off+13))))
		relBlkOff := len(f)
		f = append(f, 0x31, 0xd2, 0x31, 0xf6, 0x4c, 0x89, 0xe7, 0xe8, 0, 0, 0, 0, 0xc3)
		le.PutUint32(f[relBrOff+6:relBrOff+10], uint32(int32(relBlkOff-(relBrOff+10))))
		j1BlkOff := len(f)
		f = append(f, 0x89, 0x45, 0x28, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[j1AncOff+18:j1AncOff+22], uint32(int32(j1BlkOff-(j1AncOff+22))))
		le.PutUint32(f[j1BlkOff+4:j1BlkOff+8], uint32(int32(mergeOff-(j1BlkOff+8))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+acqOff+11), elf.R_X86_64_PC32, acqLockSym, -4)
		b.addRelaText(uint64(fnOff+defOff+13), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+defOff+23), elf.R_X86_64_PC32, assertSym, -4)
		b.addRelaText(uint64(fnOff+relBlkOff+8), elf.R_X86_64_PC32, relLockSym, -4)
		b.addFunc("_nv_v065_vidmemConstruct_IMPL", fnOff, len(f))
	}

	// ---- Row 6: kbus-rusd-bar1-lock-leak (R620-only) ----
	if isR620 {
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		f = append(f, 0xbe, 0x10, 0x00, 0x00, 0x00, 0x80, 0xbc, 0xc3, 0x28, 0x06, 0x00, 0x00, 0x00)
		// Epilogue anchor (`31 c0 5b 41 5c 41 5d 41 5e 41 5f 48 83 c5 20 c3`)
		f = append(f, 0x31, 0xc0)
		epiOff := len(f)
		f = append(f, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0x41, 0x5f, 0x48, 0x83, 0xc5, 0x20, 0xc3)
		// acqSite anchor + 26B stock acquire
		f = append(f, 0x41, 0x89, 0xc7, 0x85, 0xc0, 0x0f, 0x85, 0, 0, 0, 0)
		acqSiteOff := len(f)
		stockLock26 := []byte{
			0x8b, 0x55, 0x14, 0x48, 0x89, 0xd0, 0x48, 0xc1, 0xe0, 0x05, 0x48, 0x01, 0xd0,
			0x48, 0x8b, 0xbc, 0xc3, 0x78, 0x05, 0x00, 0x00, 0xe8, 0, 0, 0, 0,
		}
		f = append(f, stockLock26...)
		// relSite 26B + `5b 31 c0 41 5c`
		relSiteOff := len(f)
		f = append(f, stockLock26...)
		f = append(f, 0x5b, 0x31, 0xc0, 0x41, 0x5c)
		// pBar1VAS load + NULL check
		f = append(f, 0x48, 0x8b, 0x83, 0x08, 0x04, 0x00, 0x00, 0x48, 0x85, 0xc0, 0x0f, 0x84, 0, 0, 0, 0)
		jeOff := len(f) - 4
		// Additional surviving NVLOG tag
		f = append(f, 0xbf, 0xe5, 0xa1, 0x38, 0x0e)
		blk40Off := len(f)
		le.PutUint32(f[jeOff:jeOff+4], uint32(int32(blk40Off-(jeOff+4))))
		f = append(f, 0xbe, 0x00, 0x00, 0x28, 0x05,
			0xbf, 0xe5, 0xa1, 0x38, 0x0e,
			0x31, 0xc0, 0xe8, 0, 0, 0, 0,
			0xbf, 0x28, 0x05, 0x00, 0x00,
			0xe8, 0, 0, 0, 0,
			0xb8, 0x40, 0x00, 0x00, 0x00,
			0xe9, 0, 0, 0, 0,
			0x0f, 0x1f, 0x00)
		le.PutUint32(f[blk40Off+33:blk40Off+37], uint32(int32(epiOff-(blk40Off+37))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+acqSiteOff+22), elf.R_X86_64_PC32, spinAcqSym, -4)
		b.addRelaText(uint64(fnOff+relSiteOff+22), elf.R_X86_64_PC32, spinRelSym, -4)
		b.addRelaText(uint64(fnOff+blk40Off+13), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+blk40Off+23), elf.R_X86_64_PC32, assertSym, -4)
		b.addFunc("_nv_v065_kbusUpdateRusdStatistics_IMPL", fnOff, len(f))
	}

	// ---- Row 7: kgmmu-shadow-fault-lock-leak ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0x83, 0x7d, 0x10, 0x01)
		doneOff := len(f)
		lockOff := uint32(0x690)
		if isR620 {
			lockOff = 0x678
		}
		f = append(f, 0x49, 0x8b, 0xbc, 0x24)
		f = le.AppendUint32(f, lockOff)
		f = append(f, 0xe8, 0, 0, 0, 0, 0xeb, 0x39)
		for len(f) < doneOff+15+0x39 {
			f = append(f, 0x90)
		}
		epiOff := len(f)
		f = append(f, 0x5b, 0x44, 0x89, 0xe8, 0xc3)
		assertOff := len(f)
		f = append(f, 0xbf, 0x15, 0x34, 0xfc, 0x0e, 0x31, 0xc0, 0x41, 0xbd, 0x40, 0x00, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xbf, 0x9d, 0x04, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[assertOff+29:assertOff+33], uint32(int32(epiOff-(assertOff+33))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+doneOff+9), elf.R_X86_64_PC32, spinRelSym, -4)
		b.addRelaText(uint64(fnOff+assertOff+14), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+assertOff+24), elf.R_X86_64_PC32, assertSym, -4)
		b.addFunc("_nv_v065_kgmmuCopyMmuFaults_GV100", fnOff, len(f))
	}

	// ---- Row 8: eventbuf-enable-lock-leak (R580-only) ----
	if !isR620 {
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0x48, 0x83, 0xed, 0x10, 0x41, 0x83, 0xe4, 0xfc)
		epiOff := len(f)
		f = append(f, 0x5b, 0x44, 0x89, 0xe0, 0xc3)
		acqOff := len(f)
		f = append(f, 0x4c, 0x8d, 0x45, 0x04, 0x31, 0xd2, 0x31, 0xf6, 0xb9, 0x00, 0x00, 0x08, 0x00,
			0xe8, 0, 0, 0, 0,
			0x41, 0x89, 0xc4, 0x85, 0xc0, 0x0f, 0x85, 0, 0, 0, 0)
		le.PutUint32(f[acqOff+25:acqOff+29], uint32(int32(epiOff-(acqOff+29))))
		f = append(f, 0x90, 0x90)
		jneBlkOff := len(f)
		f = append(f, 0x41, 0x89, 0xc4, 0x85, 0xc0, 0x0f, 0x85, 0, 0, 0, 0)
		le.PutUint32(f[jneBlkOff+7:jneBlkOff+11], uint32(int32(epiOff-(jneBlkOff+11))))
		relOff := len(f)
		f = append(f, 0x8b, 0x7d, 0x04, 0x31, 0xf6, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[relOff+11:relOff+15], uint32(int32(epiOff-(relOff+15))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+acqOff+14), elf.R_X86_64_PC32, grpAcqSym, -4)
		b.addRelaText(uint64(fnOff+relOff+6), elf.R_X86_64_PC32, grpRelSym, -4)
		b.addFunc("_nv_v065_eventbufEnableEvent", fnOff, len(f))
	}

	// ---- Row 9: vrrmgr-spinlock-leak-1 ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0xbf, 0xa2, 0x22, 0x63, 0x0e, 0x3d, 0x05, 0x00, 0x01, 0x00)
		s40Op := byte(0xbc)
		if isR620 {
			s40Op = 0xbe
		}
		// Site 1a (falls into epilogue at +21)
		s1aOff := len(f)
		f = append(f, 0x41, s40Op, 0x40, 0x00, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xbf, 0x57, 0x09, 0x00, 0x00,
			0xe8, 0, 0, 0, 0)
		epiOff := len(f)
		f = append(f, 0x5b, 0x44, 0x89, 0xe0, 0xc3)
		// Spinlock release block jumping to epilogue
		relOff := len(f)
		if isR620 {
			f = append(f, 0x48, 0x8b, 0xbb, 0x58, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		} else {
			f = append(f, 0x49, 0x8b, 0xbe, 0x50, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		}
		le.PutUint32(f[relOff+13:relOff+17], uint32(int32(epiOff-(relOff+17))))
		// Site 1b
		s1bOff := len(f)
		f = append(f, 0x41, s40Op, 0x40, 0x00, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xbf, 0x5a, 0x09, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[s1bOff+22:s1bOff+26], uint32(int32(epiOff-(s1bOff+26))))
		// Site 1c
		s1cOff := len(f)
		f = append(f, 0x41, s40Op, 0x40, 0x00, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xbf, 0x5d, 0x09, 0x00, 0x00,
			0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[s1cOff+22:s1cOff+26], uint32(int32(epiOff-(s1cOff+26))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+s1aOff+7), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+s1aOff+17), elf.R_X86_64_PC32, assertSym, -4)
		b.addRelaText(uint64(fnOff+relOff+8), elf.R_X86_64_PC32, spinRelSym, -4)
		b.addRelaText(uint64(fnOff+s1bOff+7), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+s1bOff+17), elf.R_X86_64_PC32, assertSym, -4)
		b.addRelaText(uint64(fnOff+s1cOff+7), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+s1cOff+17), elf.R_X86_64_PC32, assertSym, -4)
		b.addFunc("_nv_v065_vrrmgrFn1", fnOff, len(f))
	}

	// ---- Row 10: vrrmgr-spinlock-leak-2 ----
	{
		b.padText(16)
		lockOff := byte(0x50)
		if isR620 {
			lockOff = 0x58
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		epiOff := len(f)
		f = append(f, 0x5b, 0xc3)
		// Surviving NVLOG tag elsewhere in function
		f = append(f, 0xbf, 0xb9, 0x9a, 0x7a, 0x0e)
		f = append(f, 0x83, 0xff, 0x1f, 0x0f, 0x86, 0, 0, 0, 0)
		blkOff := len(f)
		f = append(f, 0xbe, 0x00, 0x00, 0x36, 0x01,
			0xbf, 0xb9, 0x9a, 0x7a, 0x0e,
			0x31, 0xc0, 0xe8, 0, 0, 0, 0,
			0xbf, 0x36, 0x01, 0x00, 0x00,
			0xe8, 0, 0, 0, 0)
		f = append(f, 0xb8, 0x40, 0x00, 0x00, 0x00, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[len(f)-4:], uint32(int32(epiOff-len(f))))
		relOff := len(f)
		f = append(f, 0x49, 0x8b, 0xbf, lockOff, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x31, 0xc0, 0xe9, 0, 0, 0, 0)
		le.PutUint32(f[relOff+15:relOff+19], uint32(int32(epiOff-(relOff+19))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+blkOff+13), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addRelaText(uint64(fnOff+blkOff+23), elf.R_X86_64_PC32, assertSym, -4)
		b.addRelaText(uint64(fnOff+relOff+8), elf.R_X86_64_PC32, spinRelSym, -4)
		b.addFunc("_nv_v065_vrrmgrFn2", fnOff, len(f))
	}

	// ---- Row 11: swrl-submit-offset-units ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		for len(f) < 0x20 {
			f = append(f, 0x90)
		}
		var callRelaOff int
		if isR620 {
			callRelaOff = len(f) + 1
			f = append(f, 0xe8, 0, 0, 0, 0)
			f = append(f, 0x8b, 0x93, 0x20, 0x05, 0x00, 0x00, 0x44, 0x8b, 0x4d, 0x08, 0x8b, 0x4d, 0x0c,
				0x0f, 0xaf, 0xc2,
				0x44, 0x39, 0xc8, 0x0f, 0x87, 0xd0, 0xff, 0xff, 0xff,
				0xb8, 0x25, 0x00, 0x00, 0x00, 0xc3)
		} else {
			f = append(f, 0x49, 0x8b, 0x87, 0xf8, 0x01, 0x00, 0x00)
			callRelaOff = len(f) + 1
			f = append(f, 0xe8, 0, 0, 0, 0)
			f = append(f, 0x44, 0x8b, 0x83, 0xf8, 0x04, 0x00, 0x00, 0x44, 0x8b, 0x4d, 0x10, 0x48, 0x8b, 0x55, 0x08,
				0x41, 0x0f, 0xaf, 0xc0,
				0x44, 0x39, 0xc8, 0x0f, 0x87, 0xd0, 0xff, 0xff, 0xff,
				0xb8, 0x25, 0x00, 0x00, 0x00, 0xc3)
		}
		fnOff := b.addText(f)
		if isR620 {
			b.addRelaText(uint64(fnOff+callRelaOff), elf.R_X86_64_PC32, entrySizeSym, -4)
		} else {
			b.addRelaText(uint64(fnOff+callRelaOff), elf.R_X86_64_PC32, thunkSym, -4)
		}
		b.addFunc("_nv_v065_schedRunlistCommit", fnOff, len(f))
	}

	// ---- Row 12: swrl-chan-remove-null-guard (upstream-guarded on layoutR62073) ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		var callRelaOff int
		if layout == layoutR62073 {
			// Upstream R620.73.04+ NULL-guarded shape: cmpq $0, 0x50(%r15); je + test %rsi, %rsi; je.
			f = append(f, 0x49, 0x83, 0x7f, 0x50, 0x00, 0x0f, 0x84, 0x60, 0x00, 0x00, 0x00)
			for len(f) < 0x40 {
				f = append(f, 0x90)
			}
			f = append(f,
				0x44, 0x89, 0xe2, 0x49, 0x8b, 0x4f, 0x50,
				0x48, 0x89, 0xd0, 0x48, 0xc1, 0xe0, 0x04, 0x48, 0x01, 0xd0,
				0x48, 0x8d, 0x04, 0xc1, 0x48, 0x8b, 0x30,
				0x48, 0x85, 0xf6, 0x74, 0x16,
				0x48, 0x8b, 0x96, 0xc0, 0x04, 0x00, 0x00,
				0x89, 0xd9, 0x4c, 0x89, 0xef)
			callRelaOff = len(f) + 1
			f = append(f, 0xe8, 0, 0, 0, 0, 0xc3)
		} else if isR620 {
			for len(f) < 0x20 {
				f = append(f, 0x90)
			}
			// Preceding 42-byte (0x2a) vmsetMask bit-clear + loop-header block
			// targeted by r620New's backward short jumps (siteVA - 0x2a).
			f = append(f,
				0xb8, 0x01, 0x00, 0x00, 0x00,
				0x44, 0x89, 0xe1,
				0x48, 0xd3, 0xe0,
				0x48, 0xf7, 0xd0,
				0x49, 0x21, 0x46, 0x38,
				0x41, 0x83, 0xc4, 0x01,
				0x45, 0x39, 0x67, 0x2c,
				0x0f, 0x86, 0x8c, 0x00, 0x00, 0x00,
				0x49, 0x8b, 0x46, 0x38,
				0x4c, 0x0f, 0xa3, 0xe0,
				0x73, 0xe8)
			f = append(f,
				0x44, 0x89, 0xe2, 0x49, 0x8b, 0x4f, 0x50, 0x4c, 0x89, 0xef, 0x48, 0x89,
				0xd0, 0x48, 0xc1, 0xe0, 0x04, 0x48, 0x01, 0xd0, 0x48, 0x8d, 0x04, 0xc1,
				0x89, 0xd9, 0x48, 0x8b, 0x30, 0x48, 0x8b, 0x96, 0xc0, 0x04, 0x00, 0x00)
			callRelaOff = len(f) + 1
			f = append(f, 0xe8, 0, 0, 0, 0, 0xc3)
		} else {
			for len(f) < 0x40 {
				f = append(f, 0x90)
			}
			f = append(f,
				0x89, 0xd8, 0x48, 0x8d, 0x75, 0x1c, 0x48, 0x8d, 0x14, 0x40, 0x48, 0x8d,
				0x04, 0x90, 0x49, 0x8b, 0x96, 0xe8, 0x00, 0x00, 0x00, 0x48, 0x8d, 0x04,
				0xc2, 0x4c, 0x8b, 0x28, 0x44, 0x89, 0x65, 0x1c, 0x49, 0x8b, 0xbd, 0x98,
				0x04, 0x00, 0x00)
			callRelaOff = len(f) + 1
			f = append(f, 0xe8, 0, 0, 0, 0)
			f = append(f,
				0xb8, 0x01, 0x00, 0x00, 0x00, 0x89, 0xd9, 0x41, 0xc6, 0x85, 0x00, 0x05,
				0x00, 0x00, 0x01, 0x48, 0xd3, 0xe0, 0x48, 0xf7, 0xd0, 0x49, 0x21, 0x47,
				0x28, 0xc3)
		}
		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+callRelaOff), elf.R_X86_64_PC32, helperSym, -4)
		b.addFunc("_nv_v065_schedSwChannelRemove", fnOff, len(f))
	}

	// ---- Row 13: memscrub-wait-yield ----
	{
		b.padText(16)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		timeoutOff := len(f)
		f = append(f, 0xba, 0x36, 0x04, 0x00, 0x00)
		for len(f) < timeoutOff+0x29 {
			f = append(f, 0x90)
		}
		// +0x29: test %r13d,%r13d; je timeoutOff (-0x2e = 0xd2); cmpb $0, 0x60(%rbx); jne yieldOff (+0x5c)
		f = append(f, 0x45, 0x85, 0xed, 0x74, 0xd2, 0x80, 0x7b, 0x60, 0x00, 0x75, 0x5c)
		for len(f) < timeoutOff+0x90 {
			f = append(f, 0x90)
		}
		yieldOff := len(f) // timeoutOff + 0x90 = (jeOff+2) + 0x62 = (jneOff+2) + 0x5c
		f = append(f, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0, 0xc3)
		le.PutUint32(f[yieldOff+6:yieldOff+10], uint32(int32(timeoutOff-(yieldOff+10))))

		fnOff := b.addText(f)
		b.addRelaText(uint64(fnOff+yieldOff+1), elf.R_X86_64_PC32, osSchedThunkSym, -4)
		b.addFunc("_nv_v065_scrubWaitPages", fnOff, len(f))
	}
}

func buildSyntheticV065(layout synthConsumerLayout) []byte {
	b := newRelBuilder()
	addSyntheticV065CPURM(b, layout)
	return b.build()
}

func TestV065CPURMSyntheticAllLayouts(t *testing.T) {
	cases := []struct {
		name      string
		layout    synthConsumerLayout
		major     int
		wantCount int // rows actually applied
	}{
		{"R580", layoutR580, 580, 11},      // 10 common + eventbuf-enable-lock-leak
		{"R620.70", layoutR62070, 620, 12}, // 10 common + vidmem-copy + kbus-rusd
		{"R620.73", layoutR62073, 620, 11}, // 9 common (swrl-chan-remove skipped) + vidmem-copy + kbus-rusd
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			stock := buildSyntheticV065(tc.layout)
			plan := PatchPlan{Major: tc.major}
			rows := V065CPURMRows(tc.major)

			res, err := PatchObjectRows(stock, plan, rows)
			if err != nil {
				t.Fatalf("PatchObjectRows(%s): %v", tc.name, err)
			}
			if err := CompareText(stock, res.Data, res.Sites); err != nil {
				t.Fatalf("CompareText(%s): %v", tc.name, err)
			}

			// Verify zero active relocation overlap on every patched site.
			patchedObj, err := openTextObj(res.Data, true)
			if err != nil {
				t.Fatalf("openTextObj(patched): %v", err)
			}
			for _, s := range res.Sites {
				if err := checkNoRelocOverlap(patchedObj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("patched reloc overlap for %s: %v", s.Name, err)
				}
			}

			// Verify idempotent re-inspect reports Patched=true on every applied row.
			applied := 0
			for _, r := range rows {
				if r == "swrl-chan-remove-null-guard" && tc.layout == layoutR62073 {
					if _, err := InspectRow(res.Data, r); err == nil {
						t.Fatalf("expected swrl-chan-remove-null-guard skip on %s", tc.name)
					}
					continue
				}
				s, err := InspectRow(res.Data, r)
				if err != nil || !s.Patched {
					t.Fatalf("re-inspect %s on %s: site=%+v err=%v", r, tc.name, s, err)
				}
				applied++
			}
			if applied != tc.wantCount {
				t.Fatalf("applied %d rows on %s, want %d", applied, tc.name, tc.wantCount)
			}

			// Double-apply must fail closed.
			if _, err := PatchObjectRows(res.Data, plan, rows); err == nil || !strings.Contains(err.Error(), "already patched") {
				t.Fatalf("double PatchObjectRows(%s) err = %v, want already patched", tc.name, err)
			}

			// Commutativity: kchannel-cleanup-lock <-> kchannel-changrp-remove-lock in both orders produce identical bytes.
			a1, err := PatchObjectRows(stock, plan, []string{"kchannel-cleanup-lock"})
			if err != nil {
				t.Fatalf("order A step 1: %v", err)
			}
			a2, err := PatchObjectRows(a1.Data, plan, []string{"kchannel-changrp-remove-lock"})
			if err != nil {
				t.Fatalf("order A step 2: %v", err)
			}
			b1, err := PatchObjectRows(stock, plan, []string{"kchannel-changrp-remove-lock"})
			if err != nil {
				t.Fatalf("order B step 1: %v", err)
			}
			b2, err := PatchObjectRows(b1.Data, plan, []string{"kchannel-cleanup-lock"})
			if err != nil {
				t.Fatalf("order B step 2: %v", err)
			}
			if !bytes.Equal(a2.Data, b2.Data) {
				t.Fatalf("%s: kchannel Layer 1 <-> Addendum 7a not commutative", tc.name)
			}
		})
	}
}

func TestV065CPURMFailClosedPartialAndNegative(t *testing.T) {
	stock620 := buildSyntheticV065(layoutR62070)
	stock580 := buildSyntheticV065(layoutR580)

	// Negative control: minimal ELF must reject every single v0.6.5 row.
	bMin := newRelBuilder()
	bMin.padText(0x40)
	bMin.addText([]byte{0xf3, 0x0f, 0x1e, 0xfa, 0x31, 0xc0, 0xc3})
	minimal := bMin.build()
	all13 := DeduplicateRows(V065CPURMRows(580), V065CPURMRows(620))
	if len(all13) != 13 {
		t.Fatalf("expected 13 distinct v0.6.5 rows, got %d: %v", len(all13), all13)
	}
	for _, r := range all13 {
		if _, err := InspectRow(minimal, r); err == nil {
			t.Fatalf("InspectRow(%s) unexpectedly matched minimal ELF", r)
		}
	}

	// Cross-branch negative controls.
	for _, r := range []string{"vidmem-copy-lock-leak", "kbus-rusd-bar1-lock-leak"} {
		if _, err := InspectRow(stock580, r); err == nil {
			t.Fatalf("R620-only row %s unexpectedly matched R580 synthetic object", r)
		}
	}
	if _, err := InspectRow(stock620, "eventbuf-enable-lock-leak"); err == nil {
		t.Fatalf("R580-only row eventbuf-enable-lock-leak unexpectedly matched R620 synthetic object")
	}

	// Partial-state fail-closed checks on multi-site rows.
	partialCases := []struct {
		row string
		img []byte
	}{
		{"kchannel-cleanup-lock", stock620},
		{"kchannel-changrp-remove-lock", stock620},
		{"vbar2-cachedmaplist-guard", stock620},
		{"vbar2-cachedmaplist-guard", stock580},
		{"vidmem-copy-lock-leak", stock620},
		{"kbus-rusd-bar1-lock-leak", stock620},
		{"vrrmgr-spinlock-leak-1", stock620},
		{"vrrmgr-spinlock-leak-2", stock620},
		{"swrl-chan-remove-null-guard", stock580},
	}
	for _, tc := range partialCases {
		s, err := InspectRow(tc.img, tc.row)
		if err != nil {
			t.Fatalf("stock InspectRow(%s): %v", tc.row, err)
		}
		// Write ONLY primary site bytes without extraSites or reloc zeroing -> must fail closed.
		partial := append([]byte(nil), tc.img...)
		copy(partial[s.FileOffset:s.FileOffset+uint64(s.Width)], s.NewBytes)
		if _, err := InspectRow(partial, tc.row); err == nil {
			t.Fatalf("partial primary-only edit for %s did not fail closed", tc.row)
		}
	}

	// Partial-state fail-closed: omit ONLY the -br redirect on kchannel 46+46 cave
	// pairs (kchannel-cleanup-lock and kchannel-changrp-remove-lock) while applying
	// primary cave + -call + all zeroed relas -> must fail closed.
	for _, row := range []string{"kchannel-cleanup-lock", "kchannel-changrp-remove-lock"} {
		res, err := PatchObjectRows(stock620, PatchPlan{Major: 620}, []string{row})
		if err != nil {
			t.Fatalf("PatchObjectRows(%s): %v", row, err)
		}
		// Restore ONLY the -br extra site bytes back to stock.
		omitBr := append([]byte(nil), res.Data...)
		foundBr := false
		for _, s := range res.Sites {
			if strings.HasSuffix(s.Name, "-br") {
				copy(omitBr[s.FileOffset:s.FileOffset+uint64(s.Width)], s.OldBytes)
				foundBr = true
			}
		}
		if !foundBr {
			t.Fatalf("expected -br site for %s", row)
		}
		if s, err := InspectRow(omitBr, row); err == nil {
			t.Fatalf("omitting -br for %s did not fail closed (got %+v)", row, s)
		}

		// Apply all code bytes (primary + all extraSites) while leaving relas stock (unzeroed).
		unzeroed := append([]byte(nil), stock620...)
		for _, s := range res.Sites {
			copy(unzeroed[s.FileOffset:s.FileOffset+uint64(s.Width)], s.NewBytes)
		}
		if s, err := InspectRow(unzeroed, row); err == nil {
			t.Fatalf("unzeroed relas for %s did not fail closed (got %+v)", row, s)
		}
	}

	// R620 swrl-chan-remove-null-guard: corrupting the preceding 42-byte vmsetMask
	// bit-clear block must fail closed (never emit backward jumps into unverified bytes),
	// and PatchObjectRows on R620 must NOT silently skip when neither stock nor
	// upstream-guarded schedSwChannelRemove is present.
	{
		s, err := InspectRow(stock620, "swrl-chan-remove-null-guard")
		if err != nil {
			t.Fatalf("stock620 InspectRow(swrl-chan-remove-null-guard): %v", err)
		}
		corruptPre := append([]byte(nil), stock620...)
		corruptPre[s.FileOffset-0x2a] = 0x90 // corrupt mov $1, %eax at siteVA - 0x2a
		if _, err := InspectRow(corruptPre, "swrl-chan-remove-null-guard"); err == nil {
			t.Fatalf("corrupted pre-site bit-clear block for R620 swrl-chan-remove-null-guard did not fail closed")
		}
		if _, err := PatchObjectRows(corruptPre, PatchPlan{Major: 620}, []string{"swrl-chan-remove-null-guard"}); err == nil {
			t.Fatalf("PatchObjectRows silently skipped swrl-chan-remove-null-guard on R620 without verified upstream guard")
		}
	}

	// objtool safety: every v0.6.5 rela-zeroing row must clear BOTH r_info (sym=0,
	// R_X86_64_NONE) and r_addend=0 while preserving r_offset, and InspectRow must
	// fail closed if a zeroed R_X86_64_NONE rela retains a non-zero sym or addend
	// (which causes Linux objtool --link --module to reject rewritten jmp/call sites).
	for _, row := range []string{
		"kchannel-cleanup-lock",
		"kchannel-changrp-remove-lock",
		"vbar2-cachedmaplist-guard",
		"vidmem-copy-lock-leak",
		"kbus-rusd-bar1-lock-leak",
		"vrrmgr-spinlock-leak-1",
		"vrrmgr-spinlock-leak-2",
	} {
		res, err := PatchObjectRows(stock620, PatchPlan{Major: 620}, []string{row})
		if err != nil {
			t.Fatalf("PatchObjectRows(%s): %v", row, err)
		}
		var roffs []uint64
		for i := range res.Sites {
			roffs = append(roffs, res.Sites[i].allRelaOffsets()...)
		}
		if len(roffs) == 0 {
			t.Fatalf("%s: expected at least one zeroed Elf64_Rela offset", row)
		}
		for _, roff := range roffs {
			rOffVal := binary.LittleEndian.Uint64(res.Data[roff : roff+8])
			rInfo := binary.LittleEndian.Uint64(res.Data[roff+8 : roff+16])
			rAddend := binary.LittleEndian.Uint64(res.Data[roff+16 : roff+24])
			if rOffVal == 0 || rInfo != 0 || rAddend != 0 {
				t.Fatalf("%s rela@0x%x: got r_offset=0x%x r_info=0x%x r_addend=0x%x, want r_offset!=0 r_info=0 r_addend=0",
					row, roff, rOffVal, rInfo, rAddend)
			}
		}
		// Non-zero sym with R_X86_64_NONE must fail closed.
		staleSym := append([]byte(nil), res.Data...)
		binary.LittleEndian.PutUint64(staleSym[roffs[0]+8:roffs[0]+16], elf.R_INFO(1, uint32(elf.R_X86_64_NONE)))
		if s, err := InspectRow(staleSym, row); err == nil {
			t.Fatalf("%s: R_X86_64_NONE with non-zero sym did not fail closed (got %+v)", row, s)
		}
		// Non-zero addend with R_X86_64_NONE must fail closed.
		staleAddend := append([]byte(nil), res.Data...)
		binary.LittleEndian.PutUint64(staleAddend[roffs[0]+16:roffs[0]+24], ^uint64(3)) // -4
		if s, err := InspectRow(staleAddend, row); err == nil {
			t.Fatalf("%s: R_X86_64_NONE with non-zero addend did not fail closed (got %+v)", row, s)
		}
	}
}

// TestV065CPURMRealBinariesCorpusProof validates all 13 v0.6.5 rows combined
// with the full v0.6.4 baseline plan against every real Closed (6) and Open (5)
// nv-kernel.o_binary under GEFORCE_SRIOV_TEST_CORPUS_DIR.
func TestV065CPURMRealBinariesCorpusProof(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run v0.6.5 real-corpus verification")
	}

	type binEntry struct {
		name   string
		major  int
		isOpen bool
		skip1D bool
		path   string
	}
	entries := []binEntry{
		{"580.159.01-closed", 580, false, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.159.03-closed", 580, false, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.70.04-closed", 620, false, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.70.06-closed", 620, false, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.73.04-closed", 620, false, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.159.01-open", 580, true, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"580.159.03-open", 580, true, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.70.04-open", 620, true, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.70.06-open", 620, true, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.73.04-open", 620, true, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
	}
	if extra := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_EXTRA_580_196_09")); extra != "" {
		entries = append(entries, binEntry{"580.196.09-closed", 580, false, false, extra})
	}

	all13 := DeduplicateRows(V065CPURMRows(580), V065CPURMRows(620))
	testedClosed, testedOpen := 0, 0

	for _, e := range entries {
		e := e
		if _, err := os.Stat(e.path); err != nil {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			raw, err := os.ReadFile(e.path)
			if err != nil {
				t.Fatalf("read %s: %v", e.path, err)
			}
			if e.isOpen {
				testedOpen++
				for _, r := range all13 {
					if s, err := InspectRow(raw, r); err == nil {
						t.Fatalf("open binary %s unexpectedly matched closed-only row %s at 0x%x", e.name, r, s.TextOffset)
					}
				}
				return
			}
			testedClosed++

			// 1. Check cross-branch skips on stock object.
			if e.major == 580 {
				for _, r := range []string{"vidmem-copy-lock-leak", "kbus-rusd-bar1-lock-leak"} {
					if _, err := InspectRow(raw, r); err == nil {
						t.Fatalf("%s unexpectedly matched R620-only row %s", e.name, r)
					}
				}
			} else {
				if _, err := InspectRow(raw, "eventbuf-enable-lock-leak"); err == nil {
					t.Fatalf("%s unexpectedly matched R580-only row eventbuf-enable-lock-leak", e.name)
				}
				if e.skip1D {
					if _, err := InspectRow(raw, "swrl-chan-remove-null-guard"); err == nil {
						t.Fatalf("%s unexpectedly matched swrl-chan-remove-null-guard (already fixed upstream)", e.name)
					}
					stockObj, err := openTextObj(raw, true)
					if err != nil {
						t.Fatalf("%s openTextObj(stock): %v", e.name, err)
					}
					if !hasR620SwrlChanRemoveNullGuard(stockObj) {
						t.Fatalf("%s hasR620SwrlChanRemoveNullGuard = false, want true", e.name)
					}
				} else {
					stockObj, err := openTextObj(raw, true)
					if err != nil {
						t.Fatalf("%s openTextObj(stock): %v", e.name, err)
					}
					if hasR620SwrlChanRemoveNullGuard(stockObj) {
						t.Fatalf("%s hasR620SwrlChanRemoveNullGuard = true, want false", e.name)
					}
				}
			}

			// 2. Apply full production PatchPlan (v0.6.4 baseline + ConsumerPF + all v0.6.5 rows + DC + MIG + HetShortfall + P2P cross).
			plan := PatchPlan{
				Major:           e.major,
				VFCountCfg:      true,
				KeepBootDisplay: true,
				LiveMigration:   true,
				DCUnlocks:       true,
				BlackwellMIG:    e.major >= 620,
				HetShortfall:    true,
				P2P:             "cross",
			}
			// 580.196.09 scratch copy may already have P2P rows applied, so test v0.6.5 rows cleanly there
			// and full PatchObject on every stock tree binary.
			var res *PatchResult
			if strings.HasPrefix(e.name, "580.196.09") {
				res, err = PatchObjectRows(raw, plan, V065CPURMRows(e.major))
			} else {
				res, err = PatchObject(raw, plan)
			}
			if err != nil {
				t.Fatalf("%s apply failed: %v", e.name, err)
			}
			if err := CompareText(raw, res.Data, res.Sites); err != nil {
				t.Fatalf("%s CompareText failed: %v", e.name, err)
			}

			// 3. Zero remaining active reloc overlaps across every patched site.
			patchedObj, err := openTextObj(res.Data, true)
			if err != nil {
				t.Fatalf("%s openTextObj(patched): %v", e.name, err)
			}
			for _, s := range res.Sites {
				if err := checkNoRelocOverlap(patchedObj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("%s active reloc overlap on %s: %v", e.name, s.Name, err)
				}
			}

			// 4. 100% idempotency: re-inspect every applied v0.6.5 row -> Patched: true.
			v065Count := 0
			for _, r := range V065CPURMRows(e.major) {
				if e.skip1D && r == "swrl-chan-remove-null-guard" {
					continue
				}
				s, err := locateObjectRow(patchedObj, r)
				if err != nil || !s.Patched {
					t.Fatalf("%s re-inspect(%s): site=%+v err=%v", e.name, r, s, err)
				}
				v065Count++
			}

			// 5. Commutativity of Layer 1 <-> Addendum 7a on real binary.
			oA1, err := PatchObjectRows(raw, plan, []string{"kchannel-cleanup-lock"})
			if err != nil {
				t.Fatalf("%s L1->7a step1: %v", e.name, err)
			}
			oA2, err := PatchObjectRows(oA1.Data, plan, []string{"kchannel-changrp-remove-lock"})
			if err != nil {
				t.Fatalf("%s L1->7a step2: %v", e.name, err)
			}
			oB1, err := PatchObjectRows(raw, plan, []string{"kchannel-changrp-remove-lock"})
			if err != nil {
				t.Fatalf("%s 7a->L1 step1: %v", e.name, err)
			}
			oB2, err := PatchObjectRows(oB1.Data, plan, []string{"kchannel-cleanup-lock"})
			if err != nil {
				t.Fatalf("%s 7a->L1 step2: %v", e.name, err)
			}
			if !bytes.Equal(oA2.Data, oB2.Data) {
				t.Fatalf("%s Layer 1 <-> Addendum 7a not commutative", e.name)
			}

			if dumpDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_DUMP_DIR")); dumpDir != "" {
				if err := os.MkdirAll(dumpDir, 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", dumpDir, err)
				}
				if err := os.WriteFile(filepath.Join(dumpDir, e.name+".o"), res.Data, 0o644); err != nil {
					t.Fatalf("write dumped %s.o: %v", e.name, err)
				}
			}

			t.Logf("PASS %s: %d v0.6.5 rows applied, %d total sites, 0 overlaps, 100%% idempotent", e.name, v065Count, len(res.Sites))
		})
	}
	if testedClosed == 0 {
		t.Skip("no real closed binaries found")
	}
	t.Logf("verified %d closed + %d open binaries", testedClosed, testedOpen)
}
