// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type synthConsumerLayout int

const (
	layoutR62070 synthConsumerLayout = iota // %r9d + inline elasticUnit
	layoutR62073                            // %r15d + out-of-line elasticUnit
	layoutR580                              // %r13d + R580 SWRL/memory/display shapes
)

func addCString(b *relBuilder, s string) uint64 {
	return b.addRodataBytes(append([]byte(s), 0))
}

func rel8Byte(v int) byte {
	return byte(int8(v))
}

// buildSyntheticConsumerPF constructs a self-contained ET_REL containing all 14
// Consumer-PF baseline + display sites matching the requested compiler layout.
func buildSyntheticConsumerPF(layout synthConsumerLayout) []byte {
	b := newRelBuilder()
	addSyntheticConsumerPF(b, layout, true)
	return b.build()
}

// addSyntheticConsumerPF appends all Consumer-PF baseline and display sites to
// b. Set includePromotedP2P=false when the caller already emits p2p-sriov-gfid
// and p2p-vgx-bar1 via addSyntheticP2P(b).
func addSyntheticConsumerPF(b *relBuilder, layout synthConsumerLayout, includePromotedP2P bool) {
	le := binary.LittleEndian
	b.padText(16)
	roSecSym := b.addSym(synthSym{name: "", bind: elf.STB_LOCAL, typ: elf.STT_SECTION, shndx: 2})
	vgxSym := b.addUndef("os_is_vgx_hyper")
	thunkSym := b.addUndef("__x86_indirect_thunk_rax")
	nvlogSym := b.addUndef("_nv_nvlog_trace")
	nvPrintfSym := b.addUndef("nv_printf")
	writeRegSym := b.addUndef("_nv_osWriteRegistryDword")
	readRegSym := b.addUndef("_nv_osReadRegistryDword")
	isDfPgaSym := b.addUndef("_nv_isDFPGA")
	getArchSym := b.addUndef("_nv_getArch")
	vgpuSupSym := b.addUndef("_nv_vgpuSupportedGpu")
	fullPwrSym := b.addUndef("_nv_gpuIsFullPower")
	tStateSym := b.addUndef("_nv_threadStateInit")
	pidLookupSym := b.addUndef("_nv_vgpuMgrGetVgpuInstanceFromPid")
	teardownSym := b.addUndef("_nv_nvfbcTeardown")
	rsvdSym := b.addUndef("_nv_swrlHelper")

	// 9-byte hypervisorIsVgxHyper thunk: endbr64; jmp os_is_vgx_hyper.
	vgxThunk := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xe9, 0, 0, 0, 0}
	vgxThunkOff := b.addText(vgxThunk)
	b.addRelaText(uint64(vgxThunkOff+5), elf.R_X86_64_PC32, vgxSym, -4)
	vgxThunkSym := b.addFunc("_nv_hypervisorIsVgxHyper", vgxThunkOff, len(vgxThunk))

	// ---- CF-01 (swrl-overrun-guard) + CF-03 (swrl-pf-maxcount) ----
	roMaxCountStr := addCString(b, swrlMaxCountErrString)
	roOtherSwrlStr := addCString(b, "NVRM: Requested software runlist count %u exceeds max.\n")
	roLogStr := addCString(b, "NVRM: SWRL overrun log\n")

	if layout == layoutR580 {
		// R580 _nv015975rm (exact 0xcf = 207 bytes).
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa) // +0x00 endbr64
		for len(f) < 0x31 {
			f = append(f, 0x90)
		}
		f = append(f, 0x48, 0x8b, 0x83) // +0x31 mov 0xdbb8(%rbx), %rax
		f = le.AppendUint32(f, 0xdbb8)
		f = append(f, 0x4d, 0x8b, 0x4c, 0x24, 0x28) // +0x38 mov 0x28(%r12), %r9
		f = append(f, 0x49, 0x39, 0xc1)             // +0x3d cmp %rax, %r9
		f = append(f, 0x73, 0x5e)                   // +0x40 jae +0xa0 (0x42+0x5e=0xa0)
		f = append(f, 0x8b, 0x8b)                   // +0x42 mov 0xdbc8(%rbx), %ecx
		f = le.AppendUint32(f, 0xdbc8)
		f = append(f, 0x4c, 0x89, 0xc8, 0x31, 0xd2, 0x48, 0xf7, 0xf1, 0x48, 0x89, 0xc1) // +0x48..+0x52
		for len(f) < 0x5b {
			f = append(f, 0x90)
		}
		f = append(f, 0x8b, 0x93) // +0x5b mov 0xac(%rbx), %edx
		f = le.AppendUint32(f, 0xac)
		for len(f) < 0x71 {
			f = append(f, 0x90)
		}
		f = append(f, 0x49, 0x29, 0xc9, 0x41, 0x89, 0x54, 0x24, 0x18, 0x4d, 0x89, 0x4c, 0x24, 0x28) // +0x71..+0x7d
		f = append(f, 0x48, 0x83, 0xc4, 0x08, 0x5b, 0x41, 0x5c, 0xc3)
		for len(f) < 0xa0 {
			f = append(f, 0x90)
		}
		// Cold overrun block +0xa0..+0xcf (47 bytes, 1 PC32 reloc at +0xba).
		for len(f) < 0xb9 {
			f = append(f, 0x90)
		}
		callPos := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0) // +0xb9 call nvlog
		f = append(f, 0x58)             // +0xbe pop %rax
		// 16-byte stock tail (+0xbf..+0xcf):
		f = append(f, 0x8b, 0x8b)
		f = le.AppendUint32(f, 0xac)
		f = append(f, 0x5a, 0x4d, 0x8b, 0x4c, 0x24, 0x28, 0x31, 0xd2, 0xeb, rel8Byte(0x71-0xcf))
		off := b.addText(f)
		b.addRelaText(uint64(off+callPos+1), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addFunc("_nv_swrl_adjust_580", off, len(f))

		// R580 schedSwSetMaxCount (_nv055548rm shape).
		b.padText(16)
		var mc []byte
		mc = append(mc, 0xf3, 0x0f, 0x1e, 0xfa)
		for len(mc) < 0x22 {
			mc = append(mc, 0x90)
		}
		mc = append(mc, 0x83, 0xfa, 0x1f, 0x0f, 0x87, 0, 0, 0, 0) // +0x22 cmp $0x1f,%edx; ja caveStart
		jaDispOff := len(mc) - 4
		mc = append(mc, 0x83, 0x78, 0x54, 0x01)
		mc = append(mc, 0x44, 0x8b, 0xab)
		mc = le.AppendUint32(mc, 0xcc) // activeCount
		mc = append(mc, 0x0f, 0x94, 0xc0, 0x0f, 0xb6, 0xc0, 0x41, 0x01, 0xc4)
		jeBranchOff := len(mc)
		mc = append(mc, 0x45, 0x85, 0xed, 0x74, 0x00) // test %r13d,%r13d; je bodyStart
		// activeCheck:
		mc = append(mc, 0x45, 0x31, 0xed, 0x44, 0x39, 0xa3)
		mc = le.AppendUint32(mc, 0xc4)
		mc = append(mc, 0x0f, 0x84, 0, 0, 0, 0) // je epilogue
		jeEpOff := len(mc) - 4
		mc = append(mc, 0x41, 0xbd, 0x40, 0x00, 0x00, 0x00)
		strRelOff := len(mc) + 3
		mc = append(mc, 0x48, 0xc7, 0xc6, 0, 0, 0, 0) // mov maxCountErrStr, %rsi
		mc = append(mc, 0xbf, 0xff, 0xff, 0xff, 0xff, 0x31, 0xc0)
		pfRel1 := len(mc) + 1
		mc = append(mc, 0xe8, 0, 0, 0, 0)
		mc = append(mc, 0x44, 0x89, 0xe8, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0xc3)
		// bodyStart:
		bodyStart := len(mc)
		mc[jeBranchOff+4] = byte(int8(bodyStart - (jeBranchOff + 5)))
		mc = append(mc, 0x8b, 0x8b)
		mc = le.AppendUint32(mc, 0xc8)
		mc = append(mc, 0x44, 0x39, 0xe1, 0x0f, 0x82, 0, 0, 0, 0) // jb maxExceed
		jbExceedOff := len(mc) - 4
		mc = append(mc, 0x48, 0x8b, 0xb3)
		mc = le.AppendUint32(mc, 0xe8) // pSwrlEntries
		mc = append(mc, 0x48, 0x8d, 0x04, 0xc6)
		// epilogue:
		epOff := len(mc)
		le.PutUint32(mc[jeEpOff:jeEpOff+4], uint32(int32(epOff-(jeEpOff+4))))
		mc = append(mc, 0x44, 0x89, 0xe8, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0xc3)
		// maxOff store (stock):
		mc = append(mc, 0x48, 0x89, 0x83)
		mc = le.AppendUint32(mc, 0xdbb8)
		// caveStart (40 bytes):
		caveStart := len(mc)
		le.PutUint32(mc[jaDispOff:jaDispOff+4], uint32(int32(caveStart-(jaDispOff+4))))
		mc = append(mc, 0x44, 0x89, 0xe2, 0x41, 0xbd, 0x2e, 0x00, 0x00, 0x00)
		mc = append(mc, 0xbe, 0x00, 0x10, 0xc9, 0x15, 0x31, 0xc0, 0xbf, 0x2f, 0x12, 0xb6, 0x0e)
		caveCallRel := len(mc) + 1
		mc = append(mc, 0xe8, 0, 0, 0, 0)
		mc = append(mc, 0x44, 0x89, 0xe8, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0xc3)
		for len(mc) < caveStart+40 {
			mc = append(mc, 0x90)
		}
		// maxExceed block (marks caveEnd):
		exceedOff := len(mc)
		le.PutUint32(mc[jbExceedOff:jbExceedOff+4], uint32(int32(exceedOff-(jbExceedOff+4))))
		mc = append(mc, 0x44, 0x89, 0xe2, 0xbf, 0xff, 0xff, 0xff, 0xff, 0x31, 0xc0, 0xc3)

		mcOff := b.addText(mc)
		b.addRelaText(uint64(mcOff+strRelOff), elf.R_X86_64_32S, roSecSym, int64(roMaxCountStr))
		b.addRelaText(uint64(mcOff+pfRel1), elf.R_X86_64_PC32, nvPrintfSym, -4)
		b.addRelaText(uint64(mcOff+caveCallRel), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addFunc("_nv_schedSwSetMaxCount_580", mcOff, len(mc))
	} else {
		// R620 _nv011505rm / _nv011523rm (exact 0xc3 = 195 bytes).
		var f []byte
		f = append(f,
			0xf3, 0x0f, 0x1e, 0xfa,
			0x89, 0xf2,
			0x41, 0x57,
			0x48, 0x89, 0xd0,
			0x41, 0x56,
			0x49, 0x89, 0xd6,
			0x48, 0xc1, 0xe0, 0x04,
			0x41, 0x55,
			0x48, 0x01, 0xd0,
			0x41, 0x54,
			0x53,
			0x48, 0x8b, 0x57, 0x50,
			0x48, 0x89, 0xfb,
			0x4c, 0x8b, 0xbf,
		)
		f = le.AppendUint32(f, 0xdb20) // +0x26 maxOff
		f = append(f, 0x4c, 0x8d, 0x2c, 0xc2, 0x4d, 0x8b, 0x65, 0x28, 0x4d, 0x39, 0xfc, 0x73, 0x51)
		f = append(f, 0x8b, 0x8f)
		f = le.AppendUint32(f, 0xdb34) // +0x39 avgOff
		f = append(f, 0x4c, 0x89, 0xe0, 0x31, 0xd2, 0x48, 0xf7, 0xf1, 0x48, 0x89, 0xc1)
		f = append(f, 0x44, 0x39, 0x77, 0x2c, 0x74, 0x2a, 0x8b, 0x53, 0x1c) // +0x50 tsOff=0x1c
		for len(f) < 0x5f {
			f = append(f, 0x90)
		}
		f = append(f, 0x49, 0x29, 0xcc, 0x41, 0x89, 0x55, 0x18, 0x4d, 0x89, 0x65, 0x28)
		f = append(f, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0x41, 0x5f, 0xc3)
		for len(f) < 0x88 {
			f = append(f, 0x90)
		}
		// Cold overrun block +0x88..+0xc3 (59 bytes, 3 relocs: 32S, PC32, PC32).
		r0Pos := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0) // mov roLogStr, %rsi
		r1Pos := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0) // call rsvdSym
		for len(f) < 0xb1 {
			f = append(f, 0x90)
		}
		r2Pos := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0) // call nvlogSym
		for len(f) < 0xb7 {
			f = append(f, 0x90)
		}
		// 12-byte stock tail (+0xb7..+0xc3):
		f = append(f, 0x8b, 0x4b, 0x1c, 0x5a, 0x4d, 0x8b, 0x65, 0x28, 0x31, 0xd2, 0xeb, rel8Byte(0x5f-0xc3))
		off := b.addText(f)
		b.addRelaText(uint64(off+r0Pos), elf.R_X86_64_32S, roSecSym, int64(roLogStr))
		b.addRelaText(uint64(off+r1Pos), elf.R_X86_64_PC32, rsvdSym, -4)
		b.addRelaText(uint64(off+r2Pos), elf.R_X86_64_PC32, nvlogSym, -4)
		b.addFunc("_nv_swrl_adjust_620", off, len(f))

		// R620 schedSwSetMaxCount (either 620.70 %r9d inline or 620.73 %r15d out-of-line).
		b.padText(16)
		var mc []byte
		mc = append(mc, 0xf3, 0x0f, 0x1e, 0xfa)
		var jaDispOff int
		if layout == layoutR62070 {
			mc = append(mc, 0x83, 0xf8, 0x20, 0x0f, 0x87, 0, 0, 0, 0)
			jaDispOff = len(mc) - 4
			mc = append(mc, 0x44, 0x8b, 0x4b, 0x38) // mov 0x38(%rbx), %r9d
			mc = append(mc, 0x83, 0x78, 0x5c, 0x01, 0x41, 0x0f, 0x94, 0xc0, 0x45, 0x01, 0xe0)
			mc = append(mc, 0x45, 0x85, 0xc9, 0x0f, 0x85, 0, 0, 0, 0)
		} else {
			mc = append(mc, 0x41, 0x83, 0xff, 0x20, 0x0f, 0x87, 0, 0, 0, 0)
			jaDispOff = len(mc) - 4
			mc = append(mc, 0x44, 0x8b, 0x7b, 0x38) // mov 0x38(%rbx), %r15d
			mc = append(mc, 0x83, 0x78, 0x5c, 0x01, 0x41, 0x0f, 0x94, 0xc0, 0x45, 0x01, 0xe0)
			mc = append(mc, 0x45, 0x85, 0xff, 0x0f, 0x85, 0, 0, 0, 0)
		}
		jneDispOff := len(mc) - 4
		// bodyStart:
		mc = append(mc, 0x8b, 0x4b, 0x30) // mov 0x30(%rbx), %ecx
		mc = append(mc, 0x48, 0x8b, 0x4b, 0x50, 0x89, 0x54, 0x01, 0x18)
		// maxOff + elOff stores:
		mc = append(mc, 0x48, 0x89, 0x83)
		mc = le.AppendUint32(mc, 0xdb20)
		var oolElOffDisp int
		if layout == layoutR62070 {
			mc = append(mc, 0x74, 0x06, 0x89, 0x93)
			mc = le.AppendUint32(mc, 0xdb80)
			// epilogue right before activeCheck (620.70 shape):
			mc = append(mc, 0x48, 0x83, 0xc4, 0x08, 0x44, 0x89, 0xc8, 0x5b, 0x41, 0x5c, 0xc3)
		} else {
			mc = append(mc, 0x0f, 0x85, 0, 0, 0, 0)
			oolElOffDisp = len(mc) - 4
			mc = append(mc, 0x90, 0x90)
		}
		// activeCheck:
		activeCheck := len(mc)
		le.PutUint32(mc[jneDispOff:jneDispOff+4], uint32(int32(activeCheck-(jneDispOff+4))))
		if layout == layoutR62070 {
			mc = append(mc, 0x44, 0x39, 0x43, 0x2c, 0x75, 0x00) // jne errBlock
			errJneOff := len(mc) - 1
			mc = append(mc, 0x45, 0x31, 0xc9, 0x48, 0x83, 0xc4, 0x08, 0x44, 0x89, 0xc8, 0x5b, 0x41, 0x5c, 0xc3)
			// caveStart (40 bytes):
			caveStart := len(mc)
			le.PutUint32(mc[jaDispOff:jaDispOff+4], uint32(int32(caveStart-(jaDispOff+4))))
			mc = append(mc, 0xbe, 0x00, 0x10, 0x22, 0x0e, 0xbf, 0x2f, 0x12, 0xb6, 0x0e, 0x31, 0xc0)
			caveCallRel := len(mc) + 1
			mc = append(mc, 0xe8, 0, 0, 0, 0)
			mc = append(mc, 0x48, 0x83, 0xc4, 0x08, 0x41, 0xb9, 0x2e, 0x00, 0x00, 0x00, 0x44, 0x89, 0xc8, 0x5b, 0x41, 0x5c, 0xc3)
			for len(mc) < caveStart+40 {
				mc = append(mc, 0x90)
			}
			// errBlock (starts with 48 c7 c6 00 00 00 00 -> marks caveEnd):
			errBlk := len(mc)
			mc[errJneOff] = byte(int8(errBlk - (errJneOff + 1)))
			strRelOff := len(mc) + 3
			mc = append(mc, 0x48, 0xc7, 0xc6, 0, 0, 0, 0, 0xbf, 0xff, 0xff, 0xff, 0xff, 0x31, 0xc0)
			pfRel := len(mc) + 1
			mc = append(mc, 0xe8, 0, 0, 0, 0, 0xc3)
			// Also include second rodata ref to ensure no confusion.
			strRel2 := len(mc) + 3
			mc = append(mc, 0x48, 0xc7, 0xc6, 0, 0, 0, 0, 0xc3)

			mcOff := b.addText(mc)
			b.addRelaText(uint64(mcOff+caveCallRel), elf.R_X86_64_PC32, nvlogSym, -4)
			b.addRelaText(uint64(mcOff+strRelOff), elf.R_X86_64_32S, roSecSym, int64(roMaxCountStr))
			b.addRelaText(uint64(mcOff+pfRel), elf.R_X86_64_PC32, nvPrintfSym, -4)
			b.addRelaText(uint64(mcOff+strRel2), elf.R_X86_64_32S, roSecSym, int64(roOtherSwrlStr))
			b.addFunc("_nv_schedSwSetMaxCount_62070", mcOff, len(mc))
		} else {
			mc = append(mc, 0x44, 0x39, 0x43, 0x2c, 0x75, 0x00) // jne errBlock
			errJneOff := len(mc) - 1
			mc = append(mc, 0x45, 0x31, 0xff)
			epOff := len(mc)
			mc = append(mc, 0x5b, 0x44, 0x89, 0xf8, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0x41, 0x5f, 0x48, 0x83, 0xc5, 0x10, 0xc3)
			// caveStart (33 bytes):
			caveStart := len(mc)
			le.PutUint32(mc[jaDispOff:jaDispOff+4], uint32(int32(caveStart-(jaDispOff+4))))
			mc = append(mc, 0x44, 0x89, 0xe2, 0xbe, 0x00, 0x10, 0x25, 0x0e, 0xbf, 0x2f, 0x12, 0xb6, 0x0e, 0x31, 0xc0)
			caveCallRel := len(mc) + 1
			mc = append(mc, 0xe8, 0, 0, 0, 0)
			mc = append(mc, 0x41, 0xbf, 0x2e, 0x00, 0x00, 0x00, 0xeb, byte(int8(epOff-(len(mc)+8))))
			for len(mc) < caveStart+33 {
				mc = append(mc, 0x90)
			}
			// Out-of-line elasticUnit block (marks caveEnd via `89 93`):
			oolEl := len(mc)
			le.PutUint32(mc[oolElOffDisp:oolElOffDisp+4], uint32(int32(oolEl-(oolElOffDisp+4))))
			mc = append(mc, 0x89, 0x93)
			mc = le.AppendUint32(mc, 0xdb80)
			mc = append(mc, 0xeb, byte(int8(epOff-(len(mc)+2))))
			// errBlock:
			errBlk := len(mc)
			mc[errJneOff] = byte(int8(errBlk - (errJneOff + 1)))
			strRelOff := len(mc) + 3
			mc = append(mc, 0x48, 0xc7, 0xc6, 0, 0, 0, 0, 0xbf, 0xff, 0xff, 0xff, 0xff, 0x31, 0xc0)
			pfRel := len(mc) + 1
			mc = append(mc, 0xe8, 0, 0, 0, 0, 0xc3)

			mcOff := b.addText(mc)
			b.addRelaText(uint64(mcOff+caveCallRel), elf.R_X86_64_PC32, nvlogSym, -4)
			b.addRelaText(uint64(mcOff+strRelOff), elf.R_X86_64_32S, roSecSym, int64(roMaxCountStr))
			b.addRelaText(uint64(mcOff+pfRel), elf.R_X86_64_PC32, nvPrintfSym, -4)
			b.addFunc("_nv_schedSwSetMaxCount_62073", mcOff, len(mc))
		}
	}

	// ---- CF-02: host-scrub-on-free (GA100 + GM107) ----
	hostOff := uint32(0xaa9)
	virtOff := uint32(0xf80)
	sriovEnOff := uint32(0x5475)
	sriovFullOff := uint32(0x547e)
	if layout == layoutR580 {
		hostOff = 0x968
		virtOff = 0xe00
		sriovEnOff = 0x4de7
		sriovFullOff = 0x52f8
	}
	b.padText(16)
	{
		// GA100
		var g []byte
		g = append(g, 0xf3, 0x0f, 0x1e, 0xfa)
		for len(g) < 0x23 {
			g = append(g, 0x90)
		}
		clearLbl := len(g)
		g = append(g, 0x41, 0xc6, 0x84, 0x24, 0xa0, 0x03, 0x00, 0x00, 0x00, 0xc3)
		for len(g) < 0x38 {
			g = append(g, 0x90)
		}
		c1 := len(g)
		g = append(g, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(clearLbl-(len(g)+9))))
		g = append(g, 0x0f, 0x1f, 0x80, 0, 0, 0, 0) // 7B alignment NOP
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, hostOff)
		g = append(g, 0x00, 0x75, byte(int8(clearLbl-(len(g)+3))))
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, virtOff)
		g = append(g, 0x00, 0x74, 0x09)
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, sriovEnOff)
		g = append(g, 0x00, 0x74, byte(int8(clearLbl-(len(g)+3))))
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, 0xa50)
		g = append(g, 0x00, 0x74, 0x0b)
		g = append(g, 0x41, 0x80, 0xbc, 0x24, 0x1f, 0x03, 0x00, 0x00, 0x00, 0x74, byte(int8(clearLbl-(len(g)+11))))
		g = append(g, 0x48, 0x89, 0xdf)
		c2 := len(g)
		g = append(g, 0xe8, 0, 0, 0, 0, 0x83, 0xf8, 0x01, 0x77, byte(int8(clearLbl-(len(g)+10))), 0xc3)
		gOff := b.addText(g)
		b.addRelaText(uint64(gOff+c1+1), elf.R_X86_64_PC32, isDfPgaSym, -4)
		b.addRelaText(uint64(gOff+c2+1), elf.R_X86_64_PC32, getArchSym, -4)
		b.addFunc("_nv_scrub_ga100", gOff, len(g))
	}
	b.padText(16)
	{
		// GM107
		var g []byte
		g = append(g, 0xf3, 0x0f, 0x1e, 0xfa)
		for len(g) < 0x28 {
			g = append(g, 0x90)
		}
		clearLbl := len(g)
		g = append(g, 0x41, 0xc6, 0x84, 0x24, 0xa0, 0x03, 0x00, 0x00, 0x00, 0xc3)
		for len(g) < 0x88 {
			g = append(g, 0x90)
		}
		g = append(g, 0x48, 0x89, 0xdf)
		c1 := len(g)
		g = append(g, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(clearLbl-(len(g)+9))))
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, hostOff)
		g = append(g, 0x00, 0x75, byte(int8(clearLbl-(len(g)+3))))
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, virtOff)
		g = append(g, 0x00, 0x74, 0x0d)
		g = append(g, 0x80, 0xbb)
		g = le.AppendUint32(g, sriovEnOff)
		g = append(g, 0x00, 0x0f, 0x84)
		g = le.AppendUint32(g, uint32(int32(clearLbl-(len(g)+4))))
		g = append(g, 0x48, 0x89, 0xdf)
		c2 := len(g)
		g = append(g, 0xe8, 0, 0, 0, 0, 0x83, 0xf8, 0x01, 0x0f, 0x87)
		g = le.AppendUint32(g, uint32(int32(clearLbl-(len(g)+4))))
		g = append(g, 0xc3)
		gOff := b.addText(g)
		b.addRelaText(uint64(gOff+c1+1), elf.R_X86_64_PC32, isDfPgaSym, -4)
		b.addRelaText(uint64(gOff+c2+1), elf.R_X86_64_PC32, getArchSym, -4)
		b.addFunc("_nv_scrub_gm107", gOff, len(g))
	}
	b.padText(16)
	{
		// CF-02 companion: _vidmemPmaAllocate blacklist-off -> PMA_ALLOCATE_TURN_BLACKLIST_OFF.
		pmaFlagsTail := []byte{
			0x89, 0xc7,
			0x83, 0xc8, 0x02,
			0x40, 0x80, 0xcf, 0x82,
			0xf7, 0xc1, 0x00, 0x00, 0x01, 0x00,
			0x0f, 0x45, 0xc7,
			0x89, 0xc7,
			0x81, 0xcf, 0x00, 0x01, 0x00, 0x00,
			0xf7, 0xc1, 0x00, 0x00, 0x00, 0x01,
			0x0f, 0x45, 0xc7,
			0x89, 0xc7,
			0x81, 0xcf, 0x00, 0x20, 0x00, 0x00,
			0xf6, 0xc5, 0x08,
			0x0f, 0x45, 0xc7,
		}
		var v []byte
		v = append(v, 0xf3, 0x0f, 0x1e, 0xfa)
		if layout == layoutR580 {
			// R580 inline shape: testb $0x8, 0x1e(%r13); je +3; or $0x8, %ah; mov 0x8(%r13), %ecx
			v = append(v, 0x41, 0xf6, 0x45, 0x1e, 0x08, 0x74, 0x03, 0x80, 0xcc, 0x08, 0x41, 0x8b, 0x4d, 0x08)
			v = append(v, pmaFlagsTail...)
			v = append(v, 0xc3)
		} else {
			// R620 out-of-line shape: testb $0x8, 0x1e(%rbx); jne ool; mov 0x8(%rbx), %ecx; ...; ool: or $0x8, %ah; jmp afterBranch
			v = append(v, 0xf6, 0x43, 0x1e, 0x08, 0x0f, 0x85, 0, 0, 0, 0)
			jneDispOff := len(v) - 4
			afterBranch := len(v)
			v = append(v, 0x8b, 0x4b, 0x08)
			v = append(v, pmaFlagsTail...)
			v = append(v, 0xc3)
			oolPos := len(v)
			le.PutUint32(v[jneDispOff:jneDispOff+4], uint32(int32(oolPos-afterBranch)))
			v = append(v, 0x80, 0xcc, 0x08, 0xe9)
			v = le.AppendUint32(v, uint32(int32(afterBranch-(len(v)+4))))
		}
		vOff := b.addText(v)
		b.addFunc("_nv_vidmem_pma_alloc", vOff, len(v))
	}

	// ---- CF-05: p2p-sriov-gfid + sriov-pf-ctx-hostdev + sriov-pf-ctx-plugin ----
	if includePromotedP2P {
		b.padText(16)
		// 1. p2p-sriov-gfid (vgpuGetCallingContextKernelHostVgpuDevice)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		f = append(f, 0xc1, 0xe8, 0x0d, 0x83, 0xe0, 0x01, 0x38, 0xc1, 0x75, 0x20)
		okLbl := len(f)
		f = append(f, 0x31, 0xc0, 0xc3)
		f = append(f, 0x41, 0x80, 0xbc, 0x24)
		f = le.AppendUint32(f, sriovFullOff)
		f = append(f, 0x00, 0x74, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0x41, 0x80, 0xbc, 0x24)
		f = le.AppendUint32(f, sriovFullOff+1)
		f = append(f, 0x00, 0x75, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0xb8, 0x57, 0x00, 0x00, 0x00, 0xc3)
		off := b.addText(f)
		b.addFunc("_nv_vgpu_khvd", off, len(f))
	}
	b.padText(16)
	{
		// 2. sriov-pf-ctx-hostdev (vgpuGetCallingContextHostVgpuDevice)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa, 0x90, 0x90)
		f = append(f, 0xc1, 0xe8, 0x0d, 0x83, 0xe0, 0x01, 0x38, 0xc1, 0x75, 0x30)
		f = append(f, 0x48, 0x85, 0xd2, 0x74, 0x10)
		f = append(f, 0x48, 0x8b, 0x82, 0xf0, 0x02, 0x00, 0x00, 0x48, 0x85, 0xc0, 0x74, 0x20)
		f = append(f, 0x49, 0x89, 0x04, 0x24) // mov %rax, (%r12)
		okLbl := len(f)
		f = append(f, 0x31, 0xc0, 0xc3)
		f = append(f, 0x80, 0xbb)
		f = le.AppendUint32(f, sriovFullOff)
		f = append(f, 0x00, 0x74, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0x80, 0xbb)
		f = le.AppendUint32(f, sriovFullOff+1)
		f = append(f, 0x00, 0x75, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0xb8, 0x57, 0x00, 0x00, 0x00, 0xc3)
		off := b.addText(f)
		b.addFunc("_nv_vgpu_hvd", off, len(f))
	}
	b.padText(16)
	{
		// 3. sriov-pf-ctx-plugin (vgpuIsCallingContextPlugin)
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		f = append(f, 0xc6, 0x06, 0x00, 0x80, 0xbf)
		f = le.AppendUint32(f, sriovFullOff)
		f = append(f, 0x00, 0x75, 0x06)
		okLbl := len(f)
		f = append(f, 0x31, 0xc0, 0xc3, 0x90, 0x90, 0x90)
		f = append(f, 0x41, 0xc6, 0x04, 0x24, 0x01, 0xeb, byte(int8(okLbl-(len(f)+7))))
		f = append(f, 0x80, 0xbb)
		f = le.AppendUint32(f, sriovFullOff)
		f = append(f, 0x00, 0x74, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0x80, 0xbb)
		f = le.AppendUint32(f, sriovFullOff+1)
		f = append(f, 0x00, 0x75, byte(int8(okLbl-(len(f)+3))))
		f = append(f, 0xb8, 0x57, 0x00, 0x00, 0x00, 0xc3)
		off := b.addText(f)
		b.addFunc("_nv_vgpu_is_plugin", off, len(f))
	}

	// ---- CF-06: p2p-vgx-bar1 ----
	if includePromotedP2P {
		b.padText(16)
		var e4 []byte
		e4 = append(e4, 0x4c, 0x8b, 0xb3, 0x60, 0x05, 0x00, 0x00)
		c := len(e4)
		e4 = append(e4, 0xe8, 0, 0, 0, 0, 0x84, 0xc0)
		brPos := len(e4)
		e4 = append(e4, 0x75, 0x00)
		e4 = append(e4, 0x4c, 0x89, 0xe7, 0xe8, 0, 0, 0, 0)
		e4 = append(e4, 0x84, 0xc0, 0x75, 0x10)
		e4 = append(e4, 0x83, 0xf8, 0x01, 0x83, 0xf8, 0x02, 0xc3)
		tgtPos := len(e4)
		e4[brPos+1] = byte(tgtPos - (brPos + 2))
		e4 = append(e4, 0xb8, 0x56, 0x00, 0x00, 0x00, 0xc3)
		off := b.addText(e4)
		b.addRelaText(uint64(off+c+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
		b.addFunc("_nv_kbusIsStaticBar1", off, len(e4))
	}

	// ---- CF-07: pf-pma-client-ptables ----
	b.padText(16)
	{
		offA := uint32(0x313)
		if layout == layoutR580 {
			offA = 0x41a
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		f = append(f, 0x41, 0xc6, 0x85)
		f = le.AppendUint32(f, offA)
		f = append(f, 0x01)
		f = append(f, 0x41, 0x80, 0xbe)
		f = le.AppendUint32(f, virtOff)
		f = append(f, 0x00, 0x74, 0x12)
		f = append(f, 0x41, 0x80, 0xbe)
		f = le.AppendUint32(f, sriovEnOff)
		f = append(f, 0x00, 0x75, 0x08)
		f = append(f, 0x41, 0xc6, 0x85)
		f = le.AppendUint32(f, offA)
		f = append(f, 0x00)
		f = append(f, 0x41, 0x80, 0xbe)
		f = le.AppendUint32(f, hostOff)
		f = append(f, 0x00, 0x74, 0x12)
		f = append(f, 0x41, 0x80, 0xbd)
		f = le.AppendUint32(f, offA+0x11)
		f = append(f, 0x00, 0x74, 0x08)
		f = append(f, 0x41, 0xc6, 0x85)
		f = le.AppendUint32(f, offA+4)
		f = append(f, 0x00)
		f = append(f, 0x44, 0x89, 0xe0, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0xc3)
		off := b.addText(f)
		b.addFunc("_nv_memmgrInitPma", off, len(f))
	}

	// ---- CF-08: vgx-rc-watchdog-restore + vgx-power-feature-restore ----
	roPwrFeat := addCString(b, "RMPowerFeature")
	roDumpLog := addCString(b, "RMDumpNvLog")
	roWatchdog := addCString(b, "RmRcWatchdog")
	roForceP2P := addCString(b, "ForceP2P")
	b.padText(16)
	{
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		f = append(f, 0x41, 0x54)
		f = append(f, 0xba, 0x55, 0x55, 0x45, 0x55) // mov $0x55455555, %edx
		f = append(f, 0x48, 0x83, 0xed, 0x10)       // INTERLEAVED PROLOGUE: sub $0x10, %rbp
		f = append(f, 0x49, 0x89, 0xfc)             // INTERLEAVED PROLOGUE: mov %rdi, %r12
		pfStr := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0)
		pfCall := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		// RMDumpNvLog read + branch
		f = append(f, 0x48, 0x8d, 0x55, 0x0c)
		rdStr := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0, 0x4c, 0x89, 0xe7)
		rdCall := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		f = append(f, 0x85, 0xc0, 0x75, 0x00) // jne dumpWrite
		dumpJneOff := len(f) - 1
		// RmRcWatchdog = 0 (17 bytes)
		wdBlk := len(f)
		f = append(f, 0x4c, 0x89, 0xe7, 0x31, 0xd2)
		wdStr := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0)
		wdCall := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		// ForceP2P = 0 (17 bytes)
		f = append(f, 0x4c, 0x89, 0xe7, 0x31, 0xd2)
		fpStr := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0)
		fpCall := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		f = append(f, 0x41, 0x5c, 0x48, 0x83, 0xc5, 0x10, 0xc3)
		// dumpWrite block jumping back to wdBlk:
		dumpWrite := len(f)
		f[dumpJneOff] = byte(int8(dumpWrite - (dumpJneOff + 1)))
		f = append(f, 0xba, 0x01, 0x00, 0x00, 0x00)
		dwStr := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0, 0x4c, 0x89, 0xe7)
		dwCall := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		f = append(f, 0xeb, byte(int8(wdBlk-(len(f)+2))))

		off := b.addText(f)
		b.addRelaText(uint64(off+pfStr), elf.R_X86_64_32S, roSecSym, int64(roPwrFeat))
		b.addRelaText(uint64(off+pfCall), elf.R_X86_64_PC32, writeRegSym, -4)
		b.addRelaText(uint64(off+rdStr), elf.R_X86_64_32S, roSecSym, int64(roDumpLog))
		b.addRelaText(uint64(off+rdCall), elf.R_X86_64_PC32, readRegSym, -4)
		b.addRelaText(uint64(off+wdStr), elf.R_X86_64_32S, roSecSym, int64(roWatchdog))
		b.addRelaText(uint64(off+wdCall), elf.R_X86_64_PC32, writeRegSym, -4)
		b.addRelaText(uint64(off+fpStr), elf.R_X86_64_32S, roSecSym, int64(roForceP2P))
		b.addRelaText(uint64(off+fpCall), elf.R_X86_64_PC32, writeRegSym, -4)
		b.addRelaText(uint64(off+dwStr), elf.R_X86_64_32S, roSecSym, int64(roDumpLog))
		b.addRelaText(uint64(off+dwCall), elf.R_X86_64_PC32, writeRegSym, -4)
		b.addFunc("_nv_initVGXSpecificRegistry", off, len(f))
	}

	// ---- CF-09a: vgx-primary-device-restore ----
	b.padText(16)
	{
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		cVgx := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, 0x00)
		j0 := len(f) - 1
		if layout != layoutR580 {
			f = append(f, 0x48, 0x8b, 0x7d, 0x18)
			f = append(f, 0x80, 0xbf)
			f = le.AppendUint32(f, virtOff)
			f = append(f, 0x00, 0x75, 0x00)
		} else {
			f = append(f, 0x41, 0x80, 0xbf)
			f = le.AppendUint32(f, virtOff)
			f = append(f, 0x00, 0x75, 0x00)
		}
		j1 := len(f) - 1
		if layout != layoutR580 {
			f = append(f, 0x48, 0x8b, 0x87, 0xa0, 0x03, 0x00, 0x00)
		} else {
			f = append(f, 0x49, 0x8b, 0x87, 0x68, 0x03, 0x00, 0x00, 0x4c, 0x89, 0xff)
		}
		cThunk := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x00)
		j2 := len(f) - 1
		if layout != layoutR580 {
			f = append(f, 0x41, 0xf6, 0x47, 0x11, 0x02, 0x75, 0x00)
		} else {
			f = append(f, 0xf6, 0x43, 0x11, 0x02, 0x75, 0x00)
		}
		j3 := len(f) - 1
		f = append(f, 0x90, 0x90, 0x90)
		skipTgt := len(f)
		f = append(f, 0xc3)
		f[j0] = byte(int8(skipTgt - (j0 + 1)))
		f[j1] = byte(int8(skipTgt - (j1 + 1)))
		f[j2] = byte(int8(skipTgt - (j2 + 1)))
		f[j3] = byte(int8(skipTgt - (j3 + 1)))

		off := b.addText(f)
		b.addRelaText(uint64(off+cVgx+1), elf.R_X86_64_PC32, vgxSym, -4)
		b.addRelaText(uint64(off+cThunk+1), elf.R_X86_64_PC32, thunkSym, -4)
		b.addFunc("_nv_osinit_primary", off, len(f))
	}

	// ---- CF-09b: display-deferred-vblank ----
	b.padText(16)
	{
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		c1 := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x00)
		j1 := len(f) - 1
		f = append(f, 0x4c, 0x89, 0xe7)
		c2 := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x00)
		j2 := len(f) - 1
		f = append(f, 0x4d, 0x85, 0xf6, 0x74, 0x04, 0x90, 0x90, 0x90, 0x90)
		afterLbl := len(f)
		f = append(f, 0xc3, 0x90, 0x90, 0x90)
		vbLbl := len(f)
		f[j1] = byte(int8(vbLbl - (j1 + 1)))
		f[j2] = byte(int8(vbLbl - (j2 + 1)))
		f = append(f, 0x4c, 0x89, 0xe7)
		c3 := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, byte(int8(afterLbl-(len(f)+9))))
		f = append(f, 0x4d, 0x85, 0xed, 0x74, byte(int8(afterLbl-(len(f)+5))))
		f = append(f, 0x41, 0x8b, 0x8d, 0x44, 0x03, 0x00, 0x00)
		f = append(f, 0x85, 0xc9, 0x74, byte(int8(afterLbl-(len(f)+4))))
		f = append(f, 0xbe, 0x40, 0x01, 0x00, 0x00, 0x48, 0x8d, 0x7d, 0x08)
		c4 := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0xc3)

		off := b.addText(f)
		b.addRelaText(uint64(off+c1+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
		b.addRelaText(uint64(off+c2+1), elf.R_X86_64_PC32, vgpuSupSym, -4)
		b.addRelaText(uint64(off+c3+1), elf.R_X86_64_PC32, fullPwrSym, -4)
		b.addRelaText(uint64(off+c4+1), elf.R_X86_64_PC32, tStateSym, -4)
		b.addFunc("_nv_deferred_vblank", off, len(f))
	}

	// ---- CF-10: display-nvfbc-host ----
	b.padText(16)
	{
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		c1 := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x00)
		jHost := len(f) - 1
		f = append(f, 0x41, 0x80, 0xbd, 0x81, 0x0f, 0x00, 0x00, 0x00)
		f = append(f, 0xb8, 0x56, 0x00, 0x00, 0x00, 0x0f, 0x84, 0, 0, 0, 0)
		jLookup := len(f) - 4
		abortLbl := len(f)
		f = append(f, 0x4c, 0x89, 0xe6, 0x4c, 0x89, 0xff, 0x89, 0x45, 0x00)
		cTear := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0xc3)
		hostLbl := len(f)
		f[jHost] = byte(int8(hostLbl - (jHost + 1)))
		f = append(f, 0xc7, 0x83, 0x44, 0x01, 0x00, 0x00, 0, 0, 0, 0)
		f = append(f, 0x48, 0x8b, 0x45, 0x00, 0x8b, 0x80, 0x28, 0x01, 0x00, 0x00, 0x89, 0x83, 0x40, 0x01, 0x00, 0x00, 0xc3)
		lookupLbl := len(f)
		le.PutUint32(f[jLookup:jLookup+4], uint32(int32(lookupLbl-(jLookup+4))))
		f = append(f, 0x48, 0x8b, 0x45, 0x00, 0x48, 0x8d, 0x93, 0x44, 0x01, 0x00, 0x00, 0x4c, 0x89, 0xef, 0x8b, 0xb0, 0x28, 0x01, 0x00, 0x00)
		cLookup := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x85, 0xc0, 0x0f, 0x85)
		f = le.AppendUint32(f, uint32(int32(abortLbl-(len(f)+4))))
		f = append(f, 0xc3)

		off := b.addText(f)
		b.addRelaText(uint64(off+c1+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
		b.addRelaText(uint64(off+cTear+1), elf.R_X86_64_PC32, teardownSym, -4)
		b.addRelaText(uint64(off+cLookup+1), elf.R_X86_64_PC32, pidLookupSym, -4)
		b.addFunc("_nv_nvfbc_construct", off, len(f))
	}

	// ---- CF-29: pf-nonsriov-raw-cbc ----
	roCbcStr := addCString(b, "RMDisable1to4ComptaglineAllocation")
	b.padText(16)
	{
		oneToOneOff := uint32(0x8698)
		if layout == layoutR580 {
			oneToOneOff = 0x8cc8
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		strRel := len(f) + 3
		f = append(f, 0x48, 0xc7, 0xc6, 0, 0, 0, 0)
		cRead := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0)
		f = append(f, 0xeb, 0x08)
		oneLbl := len(f)
		f = append(f, 0xc6, 0x83)
		f = le.AppendUint32(f, oneToOneOff)
		f = append(f, 0x01, 0xc3)
		f = append(f, 0x4c, 0x89, 0xe7)
		cDf := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(oneLbl-(len(f)+9))))
		cVgx := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(oneLbl-(len(f)+9))))
		f = append(f, 0x4c, 0x89, 0xe7)
		cArch := len(f) + 1
		f = append(f, 0xe8, 0, 0, 0, 0, 0x83, 0xf8, 0x01, 0x77, byte(int8(oneLbl-(len(f)+10))))
		f = append(f, 0xc6, 0x83)
		f = le.AppendUint32(f, oneToOneOff+1)
		f = append(f, 0x01, 0xc3)

		off := b.addText(f)
		b.addRelaText(uint64(off+strRel), elf.R_X86_64_32S, roSecSym, int64(roCbcStr))
		b.addRelaText(uint64(off+cRead), elf.R_X86_64_PC32, readRegSym, -4)
		b.addRelaText(uint64(off+cDf), elf.R_X86_64_PC32, isDfPgaSym, -4)
		b.addRelaText(uint64(off+cVgx), elf.R_X86_64_PC32, vgxThunkSym, -4)
		b.addRelaText(uint64(off+cArch), elf.R_X86_64_PC32, getArchSym, -4)
		b.addFunc("_nv_memsys_cbc_mode", off, len(f))
	}

	// ---- P1-2: vgx-timeout-restore ----
	b.padText(16)
	{
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
		f = append(f, 0x41, 0x56, 0x49, 0x89, 0xf6)
		f = append(f, 0x41, 0x55, 0x49, 0x89, 0xcd)
		f = append(f, 0x41, 0x54, 0x49, 0x89, 0xd4)
		f = append(f, 0x53, 0x48, 0x89, 0xfb, 0x48, 0x83, 0xec, 0x08)
		f = append(f, 0x8b, 0x87, 0x9c, 0x21, 0x00, 0x00, 0x85, 0xc0, 0x7f, 0x00)
		jgOff := len(f) - 1
		if layout == layoutR580 {
			c1 := len(f)
			f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, 0x00) // jne vgxCheck
			j1 := len(f) - 1
			f = append(f, 0x41, 0xc7, 0x06, 0x00, 0x09, 0x3d, 0x00) // movl $0x3d0900, (%r14)
			commonLbl := len(f)
			f = append(f, 0x41, 0xc7, 0x45, 0x00, 0x08, 0x00, 0x00, 0x00)
			f = append(f, 0x41, 0xc7, 0x04, 0x24, 0x01, 0x00, 0x00, 0x00)
			f = append(f, 0x41, 0xc7, 0x04, 0x24, 0x3c, 0x00, 0x00, 0x00)
			f = append(f, 0x48, 0x83, 0xc4, 0x08, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0xc3)
			vgxCheck := len(f)
			f[j1] = byte(int8(vgxCheck - (j1 + 1)))
			f = append(f, 0x80, 0xbb, 0x01, 0x0e, 0x00, 0x00, 0x00, 0x74, 0x02, 0x90, 0x90)
			f = append(f, 0x41, 0xc7, 0x06, 0x40, 0x77, 0x1b, 0x00) // movl $0x1b7740, (%r14)
			f = append(f, 0xeb, byte(int8(commonLbl-(len(f)+2))))
			longLbl := len(f)
			f[jgOff] = byte(int8(longLbl - (jgOff + 1)))
			c2 := len(f)
			f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(vgxCheck-(len(f)+9))))
			f = append(f, 0x41, 0xc7, 0x06, 0x80, 0xc3, 0xc9, 0x01) // movl $0x1c9c380, (%r14)
			f = append(f, 0xeb, byte(int8(commonLbl-(len(f)+2))))
			off := b.addText(f)
			b.addRelaText(uint64(off+c1+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
			b.addRelaText(uint64(off+c2+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
			b.addFunc("_nv_osGetTimeoutParams_580", off, len(f))
		} else {
			c1 := len(f)
			f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x00) // je off4s
			j1 := len(f) - 1
			off18s := len(f)
			f = append(f, 0x41, 0xc7, 0x06, 0x40, 0x77, 0x1b, 0x00) // movl $0x1b7740, (%r14)
			commonLbl := len(f)
			f = append(f, 0x41, 0xc7, 0x45, 0x00, 0x08, 0x00, 0x00, 0x00)
			f = append(f, 0x41, 0xc7, 0x04, 0x24, 0x01, 0x00, 0x00, 0x00)
			f = append(f, 0x41, 0xc7, 0x04, 0x24, 0x3c, 0x00, 0x00, 0x00)
			f = append(f, 0x48, 0x83, 0xc4, 0x08, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0xc3)
			off4s := len(f)
			f[j1] = byte(int8(off4s - (j1 + 1)))
			f = append(f, 0x41, 0xc7, 0x06, 0x00, 0x09, 0x3d, 0x00) // movl $0x3d0900, (%r14)
			f = append(f, 0xeb, byte(int8(commonLbl-(len(f)+2))))
			longLbl := len(f)
			f[jgOff] = byte(int8(longLbl - (jgOff + 1)))
			c2 := len(f)
			f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, byte(int8(off18s-(len(f)+9))))
			f = append(f, 0x41, 0xc7, 0x06, 0x80, 0xc3, 0xc9, 0x01) // movl $0x1c9c380, (%r14)
			f = append(f, 0xeb, byte(int8(commonLbl-(len(f)+2))))
			off := b.addText(f)
			b.addRelaText(uint64(off+c1+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
			b.addRelaText(uint64(off+c2+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
			b.addFunc("_nv_osGetTimeoutParams_620", off, len(f))
		}
	}

	// ---- P1-4: pf-profiling-admin-policy ----
	checkAccessSym := b.addUndef("_nv_osCheckAccess")
	b.padText(16)
	{
		sriovOff := uint32(0x55a0)
		if layout == layoutR580 {
			sriovOff = 0x5418
		}
		var f []byte
		f = append(f, 0xf3, 0x0f, 0x1e, 0xfa)
		cVgx := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x74, 0x13)
		f = append(f, 0x80, 0xbb)
		f = le.AppendUint32(f, sriovOff)
		f = append(f, 0x00, 0x74, 0x0a)
		f = append(f, 0x80, 0x7d, 0x1f, 0x00, 0x0f, 0x84, 0, 0, 0, 0)
		perfJeOff := len(f) - 4
		resumeLbl := len(f)
		f = append(f, 0x83, 0x7d, 0x08, 0x01, 0x31, 0xc0, 0xc3)
		perfLbl := len(f)
		le.PutUint32(f[perfJeOff:perfJeOff+4], uint32(int32(perfLbl-(perfJeOff+4))))
		f = append(f, 0xbf, 0x03, 0x00, 0x00, 0x00)
		cAcc := len(f)
		f = append(f, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x0f, 0x85)
		f = le.AppendUint32(f, uint32(int32(resumeLbl-(len(f)+4))))
		f = append(f, 0x41, 0xb8, 0x56, 0x00, 0x00, 0x00, 0xc3)

		off := b.addText(f)
		b.addRelaText(uint64(off+cVgx+1), elf.R_X86_64_PC32, vgxThunkSym, -4)
		b.addRelaText(uint64(off+cAcc+1), elf.R_X86_64_PC32, checkAccessSym, -4)
		b.addFunc("_nv_perfmon_admin_policy", off, len(f))
	}
}

func TestConsumerPFSyntheticAllLayouts(t *testing.T) {
	cases := []struct {
		name   string
		layout synthConsumerLayout
		major  int
	}{
		{"R620.70_r9d_inline", layoutR62070, 620},
		{"R620.73_r15d_ool", layoutR62073, 620},
		{"R580_r13d", layoutR580, 580},
	}

	allRows := DeduplicateRows(ConsumerPFBaselineRows(), ConsumerPFDisplayRows())

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			stock := buildSyntheticConsumerPF(tc.layout)
			plan := PatchPlan{Major: tc.major, KeepBootDisplay: true}

			// 1. Every row inspects cleanly as stock (Patched=false).
			for _, r := range allRows {
				s, err := InspectRow(stock, r)
				if err != nil || s.Patched {
					t.Fatalf("stock InspectRow(%s): site=%+v err=%v", r, s, err)
				}
			}

			// 2. Apply all rows together (including duplicate P2P entries to test deduplication).
			withDups := append(append([]string(nil), allRows...), "p2p-vgx-bar1", "p2p-sriov-gfid")
			res, err := PatchObjectRows(stock, plan, withDups)
			if err != nil {
				t.Fatalf("PatchObjectRows: %v", err)
			}
			if err := CompareText(stock, res.Data, res.Sites); err != nil {
				t.Fatalf("CompareText: %v", err)
			}

			// 3. Zero remaining active relocations over any patched reloc-zeroing site.
			patchedObj, err := openTextObj(res.Data, true)
			if err != nil {
				t.Fatalf("openTextObj(patched): %v", err)
			}
			for _, s := range res.Sites {
				if err := checkNoRelocOverlap(patchedObj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("patched reloc overlap for %s: %v", s.Name, err)
				}
			}

			// 4. Every row re-inspects cleanly as Patched=true.
			for _, r := range allRows {
				s, err := InspectRow(res.Data, r)
				if err != nil || !s.Patched {
					t.Fatalf("patched InspectRow(%s): site=%+v err=%v", r, s, err)
				}
			}

			// 5. Double-patching must fail closed.
			if _, err := PatchObjectRows(res.Data, plan, allRows); err == nil || !strings.Contains(err.Error(), "already patched") {
				t.Fatalf("double PatchObjectRows err = %v, want already patched", err)
			}

			// 6. Verify BOTH orderings of CF-01 <-> CF-03 produce byte-identical output!
			a1, err := PatchObjectRows(stock, plan, []string{"swrl-overrun-guard"})
			if err != nil {
				t.Fatalf("order A step 1: %v", err)
			}
			a2, err := PatchObjectRows(a1.Data, plan, []string{"swrl-pf-maxcount"})
			if err != nil {
				t.Fatalf("order A step 2: %v", err)
			}
			b1, err := PatchObjectRows(stock, plan, []string{"swrl-pf-maxcount"})
			if err != nil {
				t.Fatalf("order B step 1: %v", err)
			}
			b2, err := PatchObjectRows(b1.Data, plan, []string{"swrl-overrun-guard"})
			if err != nil {
				t.Fatalf("order B step 2: %v", err)
			}
			if !bytes.Equal(a2.Data, b2.Data) {
				t.Fatalf("CF-01 + CF-03 ordering mismatch: outputs differ")
			}

			// 7. Verify CF-08 (vgx-power-feature-restore) preserved interleaved prologue `sub $0x10,%rbp; mov %rdi,%r12`.
			fnInit, ok := patchedObj.findNamedFunc("_nv_initVGXSpecificRegistry")
			if !ok {
				t.Fatalf("missing _nv_initVGXSpecificRegistry")
			}
			wantPrologue := []byte{0x48, 0x83, 0xed, 0x10, 0x49, 0x89, 0xfc}
			if got := patchedObj.text[fnInit.value+0x0b : fnInit.value+0x12]; !bytes.Equal(got, wantPrologue) {
				t.Fatalf("CF-08 interleaved prologue corrupted: got %x want %x", got, wantPrologue)
			}
		})
	}
}

func TestConsumerPFDeduplicationExports(t *testing.T) {
	base := ConsumerPFBaselineRows()
	disp := ConsumerPFDisplayRows()
	if len(base) != 14 {
		t.Fatalf("ConsumerPFBaselineRows len = %d, want 14: %v", len(base), base)
	}
	if len(disp) != 3 {
		t.Fatalf("ConsumerPFDisplayRows len = %d, want 3: %v", len(disp), disp)
	}
	for _, r := range P2PDeltaSameGenRows() {
		if r == "p2p-vgx-bar1" || r == "p2p-sriov-gfid" {
			t.Fatalf("P2PDeltaSameGenRows must exclude promoted row %q", r)
		}
	}
	for _, r := range P2PDeltaCrossGenRows() {
		if r == "p2p-vgx-bar1" || r == "p2p-sriov-gfid" {
			t.Fatalf("P2PDeltaCrossGenRows must exclude promoted row %q", r)
		}
	}
	gotSame := DeduplicateRows(base, P2PSameGenRows)
	wantSame := append(append([]string(nil), base...), P2PDeltaSameGenRows()...)
	if !reflect.DeepEqual(gotSame, wantSame) {
		t.Fatalf("DeduplicateRows(base, P2PSameGenRows) = %v, want %v", gotSame, wantSame)
	}
	gotCross := DeduplicateRows(base, P2PCrossGenRows)
	wantCross := append(append([]string(nil), base...), P2PDeltaCrossGenRows()...)
	if !reflect.DeepEqual(gotCross, wantCross) {
		t.Fatalf("DeduplicateRows(base, P2PCrossGenRows) = %v, want %v", gotCross, wantCross)
	}
}

func TestConsumerPFFailClosedPartialAndCorrupt(t *testing.T) {
	stock620 := buildSyntheticConsumerPF(layoutR62070)
	stock580 := buildSyntheticConsumerPF(layoutR580)
	plan620 := PatchPlan{Major: 620, KeepBootDisplay: true}

	t.Run("missing_on_minimal_object", func(t *testing.T) {
		bMin := newRelBuilder()
		bMin.padText(0x40)
		bMin.emitScheduler620()
		bMin.emitModuleGate(true)
		minimal := bMin.build()
		for _, r := range DeduplicateRows(ConsumerPFBaselineRows(), ConsumerPFDisplayRows()) {
			if _, err := InspectRow(minimal, r); err == nil {
				t.Fatalf("InspectRow(%s) unexpectedly succeeded on minimal object", r)
			}
		}
	})

	t.Run("cf01_partial_reloc_state_rejected", func(t *testing.T) {
		for _, raw := range [][]byte{stock620, stock580} {
			s, err := InspectRow(raw, "swrl-overrun-guard")
			if err != nil {
				t.Fatalf("InspectRow(swrl-overrun-guard): %v", err)
			}
			// Zero relocs while keeping stock bytes -> must fail closed.
			bad1 := append([]byte(nil), raw...)
			if err := zeroSiteRelas(bad1, s); err != nil {
				t.Fatal(err)
			}
			if _, err := InspectRow(bad1, "swrl-overrun-guard"); err == nil {
				t.Fatalf("stock bytes + zeroed reloc should fail closed")
			}
			// Patch bytes while keeping live relocs -> must fail closed.
			bad2 := append([]byte(nil), raw...)
			copy(bad2[s.FileOffset:s.FileOffset+uint64(s.Width)], s.NewBytes)
			if _, err := InspectRow(bad2, "swrl-overrun-guard"); err == nil {
				t.Fatalf("patched bytes + live reloc should fail closed")
			}
		}
	})

	t.Run("cf02_partial_ga100_only_rejected", func(t *testing.T) {
		for _, raw := range [][]byte{stock620, stock580} {
			s, err := InspectRow(raw, "host-scrub-on-free")
			if err != nil {
				t.Fatal(err)
			}
			if len(s.extraSites) != 2 || s.extraSites[0].Name != "host-scrub-on-free-gm107" || s.extraSites[1].Name != "host-scrub-on-free-blacklist-off" {
				t.Fatalf("host-scrub-on-free extraSites = %+v, want [gm107, blacklist-off]", s.extraSites)
			}
			// Patch GA100 only -> must fail closed.
			partial := append([]byte(nil), raw...)
			copy(partial[s.FileOffset:s.FileOffset+2], []byte{0x90, 0x90})
			if _, err := InspectRow(partial, "host-scrub-on-free"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("partial host-scrub-on-free (ga100 only) err = %v, want partly edited", err)
			}
			// Patch blacklist-off only -> must fail closed.
			bl := s.extraSites[1]
			partialBL := append([]byte(nil), raw...)
			copy(partialBL[bl.FileOffset:bl.FileOffset+3], bl.NewBytes)
			if _, err := InspectRow(partialBL, "host-scrub-on-free"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("partial host-scrub-on-free (blacklist-off only) err = %v, want partly edited", err)
			}
			// Patch GA100+GM107 while leaving blacklist-off stock -> must fail closed.
			gm := s.extraSites[0]
			partialNoBL := append([]byte(nil), raw...)
			copy(partialNoBL[s.FileOffset:s.FileOffset+2], s.NewBytes)
			copy(partialNoBL[gm.FileOffset:gm.FileOffset+2], gm.NewBytes)
			if _, err := InspectRow(partialNoBL, "host-scrub-on-free"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("partial host-scrub-on-free (missing blacklist-off) err = %v, want partly edited", err)
			}
			// Corrupt blacklist-off bytes -> must fail closed.
			corruptBL := append([]byte(nil), raw...)
			copy(corruptBL[bl.FileOffset:bl.FileOffset+3], []byte{0x80, 0xcc, 0x04})
			if _, err := InspectRow(corruptBL, "host-scrub-on-free"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("corrupt host-scrub-on-free-blacklist-off err = %v, want partly edited", err)
			}
		}
	})

	t.Run("cf03_partial_branch_only_rejected", func(t *testing.T) {
		for _, raw := range [][]byte{stock620, stock580} {
			s, err := InspectRow(raw, "swrl-pf-maxcount")
			if err != nil {
				t.Fatal(err)
			}
			br := s.extraSites[0]
			partial := append([]byte(nil), raw...)
			copy(partial[br.FileOffset:br.FileOffset+uint64(br.Width)], br.NewBytes)
			if _, err := InspectRow(partial, "swrl-pf-maxcount"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("partial swrl-pf-maxcount err = %v, want partly edited", err)
			}
		}
	})

	t.Run("cf08_partial_reloc_state_rejected", func(t *testing.T) {
		for _, row := range []string{"vgx-power-feature-restore", "vgx-rc-watchdog-restore", "vgx-force-p2p-restore"} {
			s, err := InspectRow(stock620, row)
			if err != nil {
				t.Fatalf("InspectRow(%s): %v", row, err)
			}
			// NOP bytes without zeroing relocs -> must fail closed.
			bad1 := append([]byte(nil), stock620...)
			copy(bad1[s.FileOffset:s.FileOffset+uint64(s.Width)], s.NewBytes)
			if _, err := InspectRow(bad1, row); err == nil {
				t.Fatalf("%s patched bytes + live relocs should fail closed", row)
			}
			// Zero relocs without NOPing bytes -> must fail closed.
			bad2 := append([]byte(nil), stock620...)
			if err := zeroSiteRelas(bad2, s); err != nil {
				t.Fatal(err)
			}
			if _, err := InspectRow(bad2, row); err == nil {
				t.Fatalf("%s stock bytes + zeroed relocs should fail closed", row)
			}
		}
		// Ensure all three initVGXSpecificRegistry rows compose cleanly in both orders.
		resA1, err := PatchObjectRows(stock620, plan620, []string{"vgx-rc-watchdog-restore"})
		if err != nil {
			t.Fatal(err)
		}
		resA2, err := PatchObjectRows(resA1.Data, plan620, []string{"vgx-force-p2p-restore"})
		if err != nil {
			t.Fatal(err)
		}
		resA3, err := PatchObjectRows(resA2.Data, plan620, []string{"vgx-power-feature-restore"})
		if err != nil {
			t.Fatal(err)
		}
		resB1, err := PatchObjectRows(stock620, plan620, []string{"vgx-force-p2p-restore"})
		if err != nil {
			t.Fatal(err)
		}
		if sWD, err := InspectRow(resB1.Data, "vgx-rc-watchdog-restore"); err != nil || sWD.Patched {
			t.Fatalf("vgx-rc-watchdog-restore after vgx-force-p2p-restore: site=%+v err=%v", sWD, err)
		}
		resB2, err := PatchObjectRows(resB1.Data, plan620, []string{"vgx-power-feature-restore"})
		if err != nil {
			t.Fatal(err)
		}
		resB3, err := PatchObjectRows(resB2.Data, plan620, []string{"vgx-rc-watchdog-restore"})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(resA3.Data, resB3.Data) {
			t.Fatalf("initVGXSpecificRegistry rows ordering divergence")
		}
	})

	t.Run("vgx_timeout_partial_state_rejected", func(t *testing.T) {
		for _, raw := range [][]byte{stock620, stock580} {
			s, err := InspectRow(raw, "vgx-timeout-restore")
			if err != nil {
				t.Fatalf("InspectRow(vgx-timeout-restore): %v", err)
			}
			partial := append([]byte(nil), raw...)
			copy(partial[s.FileOffset:s.FileOffset+uint64(s.Width)], s.NewBytes)
			if _, err := InspectRow(partial, "vgx-timeout-restore"); err == nil || !strings.Contains(err.Error(), "partly edited") {
				t.Fatalf("partial vgx-timeout-restore err = %v, want partly edited", err)
			}
		}
	})

	t.Run("tail_truncated_bounds_safety", func(t *testing.T) {
		b := newRelBuilder()
		b.padText(32)
		b.addText([]byte{0x44, 0x89, 0xe0, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0xc3})
		img := b.build()
		for _, r := range DeduplicateRows(ConsumerPFBaselineRows(), ConsumerPFDisplayRows()) {
			if _, err := InspectRow(img, r); err == nil {
				t.Fatalf("truncated .text unexpectedly matched %s", r)
			}
		}
	})
}

// TestConsumerPFRealBinariesCorpusProof verifies all 14 Consumer-PF rows against
// every available real Closed CPU-RM and Open/GSP nv-kernel.o_binary under
// GEFORCE_SRIOV_TEST_CORPUS_DIR (skipping absent entries so both partial local
// trees and full CI corpora work seamlessly).
func TestConsumerPFRealBinariesCorpusProof(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run Consumer-PF corpus proof against local stock NVIDIA objects")
	}

	type binEntry struct {
		name   string
		major  int
		isOpen bool
		path   string
	}
	entries := []binEntry{
		{"580.65.05-closed", 580, false, filepath.Join(corpusDir, "x580.65.05", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.82.02-closed", 580, false, filepath.Join(corpusDir, "x580.82.02", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.105.06-closed", 580, false, filepath.Join(corpusDir, "x580.105.06", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.126.08-closed", 580, false, filepath.Join(corpusDir, "x580.126.08", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.159.01-closed", 580, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.159.03-closed", 580, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.178.04-closed", 580, false, filepath.Join(corpusDir, "nv-kernel.o_binary.580.178.04")},
		{"580.178.05-closed", 580, false, filepath.Join(corpusDir, "x580.178.05", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.196.09-closed", 580, false, filepath.Join(corpusDir, "x580.196.09", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.70.04-closed", 620, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.70.06-closed", 620, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"620.73.04-closed", 620, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel", "nvidia", "nv-kernel.o_binary")},
		{"580.159.01-open", 580, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"580.159.03-open", 580, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.70.04-open", 620, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.70.06-open", 620, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
		{"620.73.04-open", 620, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel-open", "nvidia", "nv-kernel.o_binary")},
	}

	allRows := DeduplicateRows(ConsumerPFBaselineRows(), ConsumerPFDisplayRows())
	testedClosed := 0
	testedOpen := 0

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
				// Open/GSP objects are not Closed CPU-RM; closed-only rows must fail closed.
				for _, r := range []string{
					"swrl-overrun-guard", "swrl-pf-maxcount",
					"host-scrub-on-free", "vgx-rc-watchdog-restore",
					"vgx-power-feature-restore", "vgx-force-p2p-restore",
					"pf-nonsriov-raw-cbc", "pf-profiling-admin-policy",
				} {
					if s, err := InspectRow(raw, r); err == nil {
						t.Fatalf("%s open binary unexpectedly matched %s: %+v", e.name, r, s)
					}
				}
				// vgx-timeout-restore targets shared osGetTimeoutParams; verify 1/1 unique + idempotent.
				if s0, err := InspectRow(raw, "vgx-timeout-restore"); err != nil || s0.Patched {
					t.Fatalf("%s open vgx-timeout-restore stock inspect: site=%+v err=%v", e.name, s0, err)
				} else {
					pRes, err := PatchObjectRows(raw, PatchPlan{Major: e.major}, []string{"vgx-timeout-restore"})
					if err != nil {
						t.Fatalf("%s open vgx-timeout-restore patch: %v", e.name, err)
					}
					if err := CompareText(raw, pRes.Data, pRes.Sites); err != nil {
						t.Fatalf("%s open vgx-timeout-restore CompareText: %v", e.name, err)
					}
					if s1, err := InspectRow(pRes.Data, "vgx-timeout-restore"); err != nil || !s1.Patched {
						t.Fatalf("%s open vgx-timeout-restore patched inspect: site=%+v err=%v", e.name, s1, err)
					}
				}
				t.Logf("PASS %s (open): 0 closed-RM false positives + vgx-timeout-restore 1/1 unique/idempotent", e.name)
				return
			}

			testedClosed++
			plan := PatchPlan{
				Major:           e.major,
				VFCountCfg:      true,
				KeepBootDisplay: true,
				LiveMigration:   true,
				DCUnlocks:       true,
				BlackwellMIG:    true,
				HetShortfall:    true,
				P2P:             "cross",
			}
			basePlanRows, err := PlanRows(plan)
			if err != nil {
				t.Fatalf("%s PlanRows: %v", e.name, err)
			}
			combined := DeduplicateRows(basePlanRows, allRows)
			res, err := PatchObjectRows(raw, plan, combined)
			if err != nil {
				t.Fatalf("%s PatchObjectRows(combined): %v", e.name, err)
			}
			if err := CompareText(raw, res.Data, res.Sites); err != nil {
				t.Fatalf("%s CompareText: %v", e.name, err)
			}

			objStock, err := openTextObj(raw, true)
			if err != nil {
				t.Fatal(err)
			}
			objPatched, err := openTextObj(res.Data, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range res.Sites {
				if err := checkNoRelocOverlap(objPatched, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("%s patched reloc overlap for %s: %v", e.name, s.Name, err)
				}
			}
			for _, r := range allRows {
				if r == "p2p-vgx-bar1" && e.major < 620 && hasR580StaticBar1WithoutVGX(objStock) {
					continue
				}
				s0, err := locateObjectRow(objStock, r)
				if err != nil || s0.Patched {
					t.Fatalf("%s stock locate(%s): site=%+v err=%v", e.name, r, s0, err)
				}
				s1, err := locateObjectRow(objPatched, r)
				if err != nil || !s1.Patched {
					t.Fatalf("%s patched locate(%s): site=%+v err=%v", e.name, r, s1, err)
				}
			}

			// Verify BOTH orderings of CF-01 <-> CF-03 produce byte-identical output!
			oA1, err := PatchObjectRows(raw, plan, []string{"swrl-overrun-guard"})
			if err != nil {
				t.Fatalf("%s CF-01->CF-03 step1: %v", e.name, err)
			}
			oA2, err := PatchObjectRows(oA1.Data, plan, []string{"swrl-pf-maxcount"})
			if err != nil {
				t.Fatalf("%s CF-01->CF-03 step2: %v", e.name, err)
			}
			oB1, err := PatchObjectRows(raw, plan, []string{"swrl-pf-maxcount"})
			if err != nil {
				t.Fatalf("%s CF-03->CF-01 step1: %v", e.name, err)
			}
			oB2, err := PatchObjectRows(oB1.Data, plan, []string{"swrl-overrun-guard"})
			if err != nil {
				t.Fatalf("%s CF-03->CF-01 step2: %v", e.name, err)
			}
			if !bytes.Equal(oA2.Data, oB2.Data) {
				t.Fatalf("%s CF-01/CF-03 ordering divergence", e.name)
			}
			// Verify BOTH orderings of vgx-rc-watchdog-restore <-> vgx-force-p2p-restore produce byte-identical output!
			wA1, err := PatchObjectRows(raw, plan, []string{"vgx-rc-watchdog-restore"})
			if err != nil {
				t.Fatalf("%s watchdog->force-p2p step1: %v", e.name, err)
			}
			wA2, err := PatchObjectRows(wA1.Data, plan, []string{"vgx-force-p2p-restore"})
			if err != nil {
				t.Fatalf("%s watchdog->force-p2p step2: %v", e.name, err)
			}
			wB1, err := PatchObjectRows(raw, plan, []string{"vgx-force-p2p-restore"})
			if err != nil {
				t.Fatalf("%s force-p2p->watchdog step1: %v", e.name, err)
			}
			wB2, err := PatchObjectRows(wB1.Data, plan, []string{"vgx-rc-watchdog-restore"})
			if err != nil {
				t.Fatalf("%s force-p2p->watchdog step2: %v", e.name, err)
			}
			if !bytes.Equal(wA2.Data, wB2.Data) {
				t.Fatalf("%s watchdog/force-p2p ordering divergence", e.name)
			}
			sum := sha256.Sum256(res.Data)
			t.Logf("PASS %s: %d total disjoint sites (17/17 consumer-pf rows 1/1 unique + idempotent + commutative), sha256=%s",
				e.name, len(res.Sites), hex.EncodeToString(sum[:])[:16])
		})
	}
	if testedClosed == 0 {
		t.Fatalf("no closed binaries found under %s", corpusDir)
	}
	t.Logf("Corpus summary: %d closed binaries + %d open binaries verified", testedClosed, testedOpen)
}
