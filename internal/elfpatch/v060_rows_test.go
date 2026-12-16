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
	"strings"
	"testing"
)

func (b *relBuilder) addRelaRodata(off uint64, typ elf.R_X86_64, symIdx uint32, addend int64) {
	b.relas = append(b.relas, synthRela{
		targetSec: ".rodata",
		offset:    off,
		typ:       typ,
		symIdx:    symIdx,
		addend:    addend,
	})
}

func (b *relBuilder) addRodataBytes(data []byte) uint64 {
	off := uint64(len(b.rodata))
	b.rodata = append(b.rodata, data...)
	return off
}

// addSyntheticV060Rows appends synthetic x86_64 code/rodata/relas for all new
// v0.6.0 rows (vf-count-cfg, vgpu-live-migration, dc-info-tesla/D1 + collision
// decoy, dc-bw-atomics/D2, dc-bw-cto/D2b [when includeD2b is true],
// dc-brand-quadro/D3, dc-gr-ws-caps/D4, mig-gpu-prop/M1, mig-validate/M2,
// mig-skyline/M3, mig-gb206-table/M4 [620 only], mig-ugpu-mask/M5v2 [620 only],
// mig-swizzid-skip/M6 [620 only], mig-smc-devid/M7 [620 only],
// mig-gi-create/M8a [620 only], mig-gi-delete/M8b [620 only], and het-shortfall).
func addSyntheticV060Rows(b *relBuilder, major int, includeD2b bool) {
	le := binary.LittleEndian
	is620 := major >= 620

	// Ensure .rodata exists and add a .text section symbol for STT_SECTION relocs.
	if len(b.rodata) == 0 {
		b.addRodataStr("synthetic-rodata")
	}
	textSecSym := b.addSym(synthSym{name: ".text", typ: elf.STT_SECTION, bind: elf.STB_LOCAL, shndx: 1})

	// 1. vf-count-cfg: rebuild kbifCacheVFInfo_TU102 + sibling + KernelBif funcTable.
	// Note: caller should NOT have emitted a duplicate vf-count function when calling this,
	// OR we emit it here cleanly.
	b.padText(16)
	cfgRead := b.addUndef("os_pci_read_v060")
	busCfgOff := uint32(0x210)
	busCycOff := uint32(0x248)
	kbifSlot := uint32(0x268)
	if is620 {
		busCfgOff = 0x238
		busCycOff = 0x270
		kbifSlot = 0x2a8
	}
	var vf []byte
	vf = append(vf, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
	vf = append(vf, 0x48, 0x8b, 0x87)
	vf = binary.LittleEndian.AppendUint32(vf, busCfgOff) // mov busCfgOff(%rdi), %rax
	vf = append(vf, 0xbe, 0xd8, 0x0b, 0x00, 0x00)
	vfCall0 := len(vf)
	vf = append(vf, 0xe8, 0, 0, 0, 0)
	vf = append(vf, 0x0f, 0xb7, 0x45, 0x06)
	vf = append(vf, 0x89, 0x83, 0x10, 0x00, 0x00, 0x00)
	vf = append(vf, 0xbe, 0xe0, 0x0b, 0x00, 0x00)
	var barCalls []int
	for _, bar := range [][]byte{
		{0xbe, 0xf0, 0x0b, 0x00, 0x00},
		{0xbe, 0xf4, 0x0b, 0x00, 0x00},
		{0xbe, 0xf8, 0x0b, 0x00, 0x00},
		{0xbe, 0xfc, 0x0b, 0x00, 0x00},
		{0xbe, 0x00, 0x0c, 0x00, 0x00},
	} {
		vf = append(vf, bar...)
		barCalls = append(barCalls, len(vf))
		vf = append(vf, 0xe8, 0, 0, 0, 0)
	}
	vf = append(vf, 0xc3)
	vfOff := b.addText(vf)
	b.addRelaText(uint64(vfOff+vfCall0+1), elf.R_X86_64_PC32, cfgRead, -4)
	for _, c := range barCalls {
		b.addRelaText(uint64(vfOff+c+1), elf.R_X86_64_PC32, cfgRead, -4)
	}
	vfSym := b.addFunc("_nv_kbif_vfinfo_tu102", vfOff, len(vf))

	// Sibling kbifCacheVFInfo_GH100 (> 0x40 bytes) using busCycOff
	b.padText(16)
	var sib []byte
	sib = append(sib, 0xf3, 0x0f, 0x1e, 0xfa, 0x48, 0x8b, 0x87)
	sib = binary.LittleEndian.AppendUint32(sib, busCycOff)
	sib = append(sib, bytes.Repeat([]byte{0x90}, 0x50)...)
	sib = append(sib, 0xc3)
	sibOff := b.addText(sib)
	sibSym := b.addFunc("_nv_kbif_vfinfo_gh100", sibOff, len(sib))

	// KernelBif funcTable (> 0x800 bytes) storing both TU102 and GH100 at kbifSlot
	b.padText(16)
	var kbifFT []byte
	kbifFT = append(kbifFT, 0xf3, 0x0f, 0x1e, 0xfa)
	tuStoreRel := len(kbifFT) + 7
	kbifFT = append(kbifFT, 0x48, 0xc7, 0x87)
	kbifFT = binary.LittleEndian.AppendUint32(kbifFT, kbifSlot)
	kbifFT = append(kbifFT, 0, 0, 0, 0)
	sibStoreRel := len(kbifFT) + 7
	kbifFT = append(kbifFT, 0x48, 0xc7, 0x87)
	kbifFT = binary.LittleEndian.AppendUint32(kbifFT, kbifSlot)
	kbifFT = append(kbifFT, 0, 0, 0, 0)
	kbifFT = append(kbifFT, bytes.Repeat([]byte{0x90}, 0x900)...)
	kbifFT = append(kbifFT, 0xc3)
	kbifFTOff := b.addText(kbifFT)
	b.addRelaText(uint64(kbifFTOff+tuStoreRel), elf.R_X86_64_32S, vfSym, 0)
	b.addRelaText(uint64(kbifFTOff+sibStoreRel), elf.R_X86_64_32S, sibSym, 0)
	b.addFunc("_nv_kbif_functable", kbifFTOff, len(kbifFT))

	// 2. vgpu-live-migration: RMCTRL 0x2080400a -> callee with allowlist check + Volta shift.
	b.padText(16)
	allowSym := b.addUndef("_nv_mig_allowlist")
	var lmCallee []byte
	lmCallee = append(lmCallee, 0xf3, 0x0f, 0x1e, 0xfa)
	lmCallPos := len(lmCallee)
	lmCallee = append(lmCallee, 0xe8, 0, 0, 0, 0)                   // call allowlist
	lmCallee = append(lmCallee, 0x84, 0xc0, 0x74, 0x67)             // test %al,%al; je +0x67
	lmCallee = append(lmCallee, 0x44, 0x89, 0xe2, 0xc1, 0xea, 0x10) // Volta shift
	lmCallee = append(lmCallee, 0xc3)
	lmCalleeOff := b.addText(lmCallee)
	b.addRelaText(uint64(lmCalleeOff+lmCallPos+1), elf.R_X86_64_PC32, allowSym, -4)
	lmCalleeSym := b.addFunc("_nv_vgpu_check_mig", lmCalleeOff, len(lmCallee))

	b.padText(16)
	var lmRM []byte
	lmRM = append(lmRM, 0xf3, 0x0f, 0x1e, 0xfa)
	lmRMCall := len(lmRM)
	lmRM = append(lmRM, 0xe8, 0, 0, 0, 0, 0xc3)
	lmRMOff := b.addText(lmRM)
	b.addRelaText(uint64(lmRMOff+lmRMCall+1), elf.R_X86_64_PC32, lmCalleeSym, -4)
	lmRMSym := b.addFunc("_nv_rmctrl_2080400a", lmRMOff, len(lmRM))

	roLM := b.addRodataBytes(make([]byte, 24))
	le.PutUint32(b.rodata[roLM+16:roLM+20], 0x2080400a)
	b.addRelaRodata(roLM, elf.R_X86_64_64, lmRMSym, 0)

	// 3. D1 (dc-info-tesla) + raw .rodata collision decoy + D2 (dc-bw-atomics) + D3 (dc-brand-quadro).
	b.padText(16)
	teslaOff := uint32(0x5430) // 580.196.09 drifted offset!
	if is620 {
		teslaOff = 0x55a8
	}
	helperSym := b.addUndef("_nv_gpu_get_info_helper")
	var d1Disp []byte
	d1Disp = append(d1Disp, 0xf3, 0x0f, 0x1e, 0xfa)
	d1Disp = append(d1Disp, 0x83, 0xf8, 0x11, 0x0f, 0x85, 0x50, 0x00, 0x00, 0x00) // cmp $0x11,%eax; jne
	if is620 {
		d1Disp = append(d1Disp, 0x41, 0x80, 0xbc, 0x24, 0x80, 0x0f, 0x00, 0x00, 0x00) // cmpb $0, 0xf80(%r12)
		d1Disp = append(d1Disp, 0x41, 0x0f, 0xb6, 0x84, 0x24)
		d1Disp = binary.LittleEndian.AppendUint32(d1Disp, teslaOff) // movzbl teslaOff(%r12), %eax
	} else {
		d1Disp = append(d1Disp, 0x41, 0x80, 0xbd, 0x08, 0x0e, 0x00, 0x00, 0x00) // cmpb $0, 0xe08(%r13)
		d1Disp = append(d1Disp, 0x41, 0x0f, 0xb6, 0x85)
		d1Disp = binary.LittleEndian.AppendUint32(d1Disp, teslaOff) // movzbl teslaOff(%r13), %eax
	}
	d1CallPos := len(d1Disp)
	d1Disp = append(d1Disp, 0xe8, 0, 0, 0, 0) // call helper
	d1Disp = append(d1Disp, 0x84, 0xc0)       // test %al,%al
	if is620 {
		d1Disp = append(d1Disp, 0x0f, 0x85, 0xdd, 0xf9, 0xff, 0xff) // jne rel32
	} else {
		d1Disp = append(d1Disp, 0x0f, 0x84, 0x76, 0x0e, 0x00, 0x00) // je rel32
	}
	d1Disp = append(d1Disp, 0xc7, 0x45, 0x2c, 0x01, 0x00, 0x00, 0x00, 0xc3)
	d1DispOff := b.addText(d1Disp)
	b.addRelaText(uint64(d1DispOff+d1CallPos+1), elf.R_X86_64_PC32, helperSym, -4)
	b.addFunc("_nv_gpu_get_info_v2_disp", d1DispOff, len(d1Disp))

	// 14-byte tail-jmp thunk using STT_SECTION .text relocation (matching real NVIDIA binaries).
	b.padText(16)
	d1Thunk := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xba, 0x01, 0x00, 0x00, 0x00, 0xe9, 0, 0, 0, 0}
	d1ThunkOff := b.addText(d1Thunk)
	b.addRelaText(uint64(d1ThunkOff+10), elf.R_X86_64_PC32, textSecSym, int64(d1DispOff)-4)
	d1ThunkSym := b.addFunc("_nv_rmctrl_20800102", d1ThunkOff, len(d1Thunk))

	// Raw .rodata collision decoy (NO reloc at -16!) before the real RMCTRL entry:
	roDecoy := b.addRodataBytes(make([]byte, 24))
	le.PutUint32(b.rodata[roDecoy+16:roDecoy+20], 0x20800102)
	// Real RMCTRL entry with R_X86_64_64 reloc at -16:
	roD1 := b.addRodataBytes(make([]byte, 24))
	le.PutUint32(b.rodata[roD1+16:roD1+20], 0x20800102)
	b.addRelaRodata(roD1, elf.R_X86_64_64, d1ThunkSym, 0)

	// D2: kbifAllowGpuReqPcieAtomics_GB202
	b.padText(16)
	d2 := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0x80, 0xbf}
	d2 = binary.LittleEndian.AppendUint32(d2, teslaOff)
	d2 = append(d2, 0x00, 0x0f, 0x95, 0xc0, 0xc3)
	d2Off := b.addText(d2)
	b.addFunc("_nv_kbif_atomics_gb202", d2Off, len(d2))

	// D2b: kbifUpdateCplToWar5656465_GB202 (present on R580.178.04+ and all R620+)
	if includeD2b {
		b.padText(16)
		d2b := []byte{
			0xf3, 0x0f, 0x1e, 0xfa, // endbr64
			0x41, 0x54, // push %r12
			0x48, 0x83, 0xed, 0x10, // sub $0x10, %rbp
			0x80, 0xbf, // cmpb $0, bIsGeforce(%rdi)
		}
		d2b = binary.LittleEndian.AppendUint32(d2b, teslaOff-6)
		d2b = append(d2b,
			0x00,
			0x49, 0x89, 0xfc, // mov %rdi, %r12
			0xc7, 0x45, 0x0c, 0x00, 0x00, 0x00, 0x00, // movl $0, 0xc(%rbp)
			0x75, 0x43, // jne +0x43 (epilogue)
			0x48, 0x8b, 0x87, // mov busCycOff(%rdi), %rax
		)
		d2b = binary.LittleEndian.AppendUint32(d2b, busCycOff)
		d2b = append(d2b,
			0x48, 0x8d, 0x55, 0x0c, // lea 0xc(%rbp), %rdx
			0xbe, 0x88, 0x00, 0x00, 0x00, // mov $0x88, %esi
			0x90, 0x90, 0x90, 0x90, 0x90, // placeholder call
			0x85, 0xc0, 0x75, 0x20, // test %eax,%eax; jne
			0x8b, 0x55, 0x0c, // mov 0xc(%rbp), %edx
			0xf6, 0xc2, 0x0f, // test $0xf, %dl
			0x75, 0x16, // jne epilogue
			0x83, 0xe2, 0xf0, // and $~0xf, %edx
			0x83, 0xca, 0x09, // or $0x9, %edx
		)
		for len(d2b) < 0x1d+0x43 {
			d2b = append(d2b, 0x90)
		}
		d2b = append(d2b, 0x41, 0x5c, 0x48, 0x83, 0xc5, 0x10, 0xc3) // pop %r12; add $0x10,%rbp; ret
		d2bOff := b.addText(d2b)
		b.addFunc("_nv_kbif_cpl_to_gb202", d2bOff, len(d2b))
	}

	// D3: NV0080_CTRL_CMD_GPU_GET_BRAND_CAPS bit 0
	b.padText(16)
	d3 := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0x41, 0x80, 0xbc, 0x24}
	d3 = binary.LittleEndian.AppendUint32(d3, teslaOff-5)
	d3 = append(d3, 0x00, 0x0f, 0x95, 0xc3, 0x41, 0x80, 0xbc, 0x24)
	d3 = binary.LittleEndian.AppendUint32(d3, teslaOff-2)
	d3 = append(d3, 0x00, 0xc3)
	d3Off := b.addText(d3)
	b.addFunc("_nv_gpu_brand_caps", d3Off, len(d3))

	// D4: OBJGR workstation MAXCLIPS=8 + skip GeForce cap mask (both R580 and R620+)
	b.padText(16)
	maxClipsOff := uint32(0x1604)
	grFlagOff := uint32(0x158b)
	if is620 {
		maxClipsOff = 0x1264
		grFlagOff = 0x11eb
	}
	var d4 []byte
	d4 = append(d4, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
	d4 = append(d4, 0x41, 0x80, 0xbc, 0x24)
	d4 = binary.LittleEndian.AppendUint32(d4, teslaOff-5) // cmpb $0, bIsQuadro(%r12)
	d4 = append(d4, 0x00)
	d4JnePos := len(d4)
	d4 = append(d4, 0x0f, 0x85, 0, 0, 0, 0) // jne target (filled below)
	d4 = append(d4, 0xc6, 0x83)
	d4 = binary.LittleEndian.AppendUint32(d4, grFlagOff)
	d4 = append(d4, 0x01)
	d4 = append(d4, 0xc7, 0x83)
	d4 = binary.LittleEndian.AppendUint32(d4, maxClipsOff)
	d4 = append(d4, 0x01, 0x00, 0x00, 0x00) // movl $1, maxClipsOff(%rbx)
	d4 = append(d4, 0x41, 0x80, 0xbc, 0x24)
	d4 = binary.LittleEndian.AppendUint32(d4, teslaOff-7) // cmpb $0, bIsTitan(%r12)
	d4 = append(d4, 0x00, 0xc3)
	d4Tgt := len(d4)
	binary.LittleEndian.PutUint32(d4[d4JnePos+2:d4JnePos+6], uint32(int32(d4Tgt-(d4JnePos+6))))
	d4 = append(d4, 0xc7, 0x83)
	d4 = binary.LittleEndian.AppendUint32(d4, maxClipsOff)
	d4 = append(d4, 0x08, 0x00, 0x00, 0x00) // movl $8, maxClipsOff(%rbx)
	d4 = append(d4, 0xb9, 0x01, 0x01, 0x00, 0x00, 0xc3)
	d4Off := b.addText(d4)
	b.addFunc("_nv_gr_state_preinit", d4Off, len(d4))

	// D4 sub-site: grInitCaps capsTbl[1] bit-2 immediate (`83 c8 06` -> `83 c8 02`)
	b.padText(16)
	var d4Caps []byte
	d4Caps = append(d4Caps,
		0x0f, 0xb6, 0x45, 0x0a, // movzbl 0xa(%rbp), %eax
		0x66, 0x81, 0x4d, 0x09, 0xb0, 0x02, // orw $0x2b0, 0x9(%rbp)
		0x89, 0xc2, // mov %eax, %edx
		0x83, 0xca, 0x02, // or $0x2, %edx
		0x80, 0xbb, // cmpb $0x0, <pGr_quadro_off>(%rbx)
	)
	d4Caps = binary.LittleEndian.AppendUint32(d4Caps, grFlagOff-2)
	d4Caps = append(d4Caps,
		0x00,       // $0x0
		0x74, 0x05, // je +5
		0x83, 0xc8, 0x06, // or $0x6, %eax  [1B sub-site: 06 -> 02]
		0x89, 0xc2, // mov %eax, %edx
		0xc3, // ret
	)
	d4CapsOff := b.addText(d4Caps)
	b.addFunc("_nv_gr_init_caps", d4CapsOff, len(d4Caps))

	// W2: dc-w2-present-pace (OBJGR Quadro HW HAL dispatcher, both R580 and R620)
	b.padText(16)
	var w2 []byte
	w2RegModRM := byte(0xbe) // %r14 on R580
	w2VirtOff := uint32(0x0992)
	w2Disp1 := byte(0x35)
	w2Disp2 := byte(0x2b)
	w2GrFlag := uint32(0x160c)
	if is620 {
		w2RegModRM = 0xbd // %r13 on R620
		w2VirtOff = 0x0adb
		w2Disp1 = 0x65
		w2Disp2 = 0x5b
		w2GrFlag = 0x126c
	}
	w2 = append(w2,
		0xf3, 0x0f, 0x1e, 0xfa, // endbr64
		0x48, 0xb8, 0x01, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, // movabs $0xffffffff00000001, %rax
		0x41, 0x80, w2RegModRM,
	)
	w2 = binary.LittleEndian.AppendUint32(w2, teslaOff-5) // cmpb $0, bIsQuadro(%r13|%r14)
	w2 = append(w2, 0x00)
	w2 = append(w2, 0x74, w2Disp1) // [2B site: 74 xx -> 90 90]
	w2 = append(w2, 0x41, 0x80, w2RegModRM)
	w2 = binary.LittleEndian.AppendUint32(w2, w2VirtOff) // cmpb $0, bIsVirtual(%r13|%r14)
	w2 = append(w2, 0x00, 0x75, w2Disp2)                 // jne same target
	w2 = append(w2, 0x41, 0x80, 0xbc, 0x24)
	w2 = binary.LittleEndian.AppendUint32(w2, w2GrFlag) // cmpb $0, grFlag(%r12)
	w2 = append(w2, 0x00)
	w2 = append(w2, bytes.Repeat([]byte{0x90}, int(w2Disp1)+4)...)
	w2 = append(w2, 0xc3)
	w2Off := b.addText(w2)
	b.addFunc("_nv_gr_quadro_hw_hal", w2Off, len(w2))

	// D5: dc-nvenc-unlimited (RMCTRL 0x20808165 handler, both R580 and R620)
	b.padText(16)
	d5SubOff := uint32(0x158)
	d5GpuOff := uint32(0xe0)
	d5FlagOff := uint32(0x6d65)
	if is620 {
		d5SubOff = 0x160
		d5GpuOff = 0xe8
		d5FlagOff = 0x5bbc
	}
	var d5 []byte
	d5 = append(d5, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
	d5 = append(d5, 0x48, 0x8b, 0x87)
	d5 = binary.LittleEndian.AppendUint32(d5, d5SubOff)
	d5 = append(d5, 0x48, 0x8b, 0x80)
	d5 = binary.LittleEndian.AppendUint32(d5, d5GpuOff)
	d5 = append(d5, 0x0f, 0xb6, 0x80)
	d5 = binary.LittleEndian.AppendUint32(d5, d5FlagOff) // [7B site: -> b0 01 90 90 90 90 90]
	d5 = append(d5, 0x88, 0x06, 0x31, 0xc0, 0xc3)
	d5Off := b.addText(d5)
	d5Sym := b.addFunc("_nv_rmctrl_20808165", d5Off, len(d5))
	roD5 := b.addRodataBytes(make([]byte, 24))
	le.PutUint32(b.rodata[roD5+16:roD5+20], 0x20808165)
	b.addRelaRodata(roD5, elf.R_X86_64_64, d5Sym, 0)

	// D6: dc-cuda-p0-clocks (OBJPERF PSTATE_FLAG_CUDA_SAFE loop check, both R580 and R620)
	b.padText(16)
	d6MaxPstateOff := uint32(0x88218)
	if is620 {
		d6MaxPstateOff = 0x88a10
	}
	var d6 []byte
	d6 = append(d6, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
	d6LoopHead := len(d6)
	d6 = append(d6, 0x41, 0x80, 0x7d, 0x00, 0x00) // cmpb $0x0, 0x0(%r13)
	d6 = append(d6, 0x74, 0x30)                   // je epilogue
	d6 = append(d6, 0x31, 0xc9, 0x31, 0xd2)       // xor %ecx,%ecx; xor %edx,%edx
	d6 = append(d6, 0x49, 0x8b, 0x45, 0x40)       // mov 0x40(%r13), %rax
	d6 = append(d6, 0x48, 0x8d, 0x75, 0x0e)       // lea 0xe(%rbp), %rsi
	d6 = append(d6, 0x4c, 0x89, 0xef)             // mov %r13, %rdi
	d6 = append(d6, 0x90, 0x90, 0x90, 0x90, 0x90) // placeholder call
	d6 = append(d6, 0x48, 0x85, 0xc0, 0x74, 0x17) // test %rax,%rax; je epilogue
	d6 = append(d6, 0xf6, 0x40, 0x38, 0x80)       // testb $0x80, 0x38(%rax)
	d6BackDisp := byte(int8(d6LoopHead - (len(d6) + 2)))
	d6 = append(d6, 0x74, d6BackDisp)                   // [1B site: 74 -> eb]
	d6 = append(d6, 0x0f, 0xb6, 0x40, 0x3c, 0x89, 0x83) // movzbl 0x3c(%rax), %eax; mov %eax, disp(%rbx)
	d6 = binary.LittleEndian.AppendUint32(d6, d6MaxPstateOff)
	d6 = append(d6, 0x41, 0x80, 0x7d, 0x00, 0x00) // cmpb $0x0, 0x0(%r13)
	d6LoopBodyDisp := byte(int8((d6LoopHead + 7) - (len(d6) + 2)))
	d6 = append(d6, 0x75, d6LoopBodyDisp, 0xc3) // jne loop_body; ret
	d6Off := b.addText(d6)
	b.addFunc("_nv_perf_cuda_limit_init", d6Off, len(d6))

	// 4. Blackwell MIG M1 (mig-gpu-prop)
	b.padText(16)
	var m1 []byte
	if is620 {
		prop := uint32(0x0a6b)
		m1 = append(m1, 0x89, 0xd1, 0xbe, 0x07, 0x60, 0x00, 0x00)
		m1 = append(m1, 0x83, 0xe1, 0x1f, 0x48, 0xd3, 0xee, 0x83, 0xe6, 0x01, 0x40, 0x88, 0xb7)
		m1 = binary.LittleEndian.AppendUint32(m1, prop)
		m1 = append(m1, 0xbe, 0xfe, 0x00, 0x00, 0x00, 0xc6, 0x87)
		m1 = binary.LittleEndian.AppendUint32(m1, prop+2)
		m1 = append(m1, 0x00, 0x40, 0x88, 0xb7)
		m1 = binary.LittleEndian.AppendUint32(m1, prop+3)
		m1 = append(m1, 0xc3)
	} else {
		prop := uint32(0x0a53)
		m1 = append(m1, 0x41, 0xb8, 0x66, 0x00, 0x00, 0x00)
		m1 = append(m1, 0x49, 0xd3, 0xe8, 0x41, 0x83, 0xe0, 0x01, 0x44, 0x88, 0x87)
		m1 = binary.LittleEndian.AppendUint32(m1, prop)
		m1 = append(m1, 0x41, 0xb8, 0xe0, 0x0f, 0x00, 0x00)
		m1 = append(m1, 0x44, 0x88, 0x87)
		m1 = binary.LittleEndian.AppendUint32(m1, prop+3)
		m1 = append(m1, 0xc3)
	}
	m1Off := b.addText(m1)
	b.addFunc("_nv_gpu_mig_prop", m1Off, len(m1))

	// 5. Blackwell MIG M2 (mig-validate) — test dynamic ret1 displacement (`0x36` on 580, `0x2e` on 620)
	b.padText(16)
	ret1Pad := 0x31 // makes jmpDisp = 0x36 (jeDisp = 0x31)
	if is620 {
		ret1Pad = 0x29 // makes jmpDisp = 0x2e (jeDisp = 0x29)
	}
	var m2 []byte
	m2 = append(m2, 0x8b, 0x55, 0x0c, 0x31, 0xc0, 0x85, 0xd2, 0x75, 0x23)
	m2 = append(m2, 0x48, 0x85, 0xdb, 0x74, byte(ret1Pad))
	m2 = append(m2, bytes.Repeat([]byte{0x90}, ret1Pad)...)
	m2 = append(m2, 0xb8, 0x01, 0x00, 0x00, 0x00, 0xc3)
	m2Off := b.addText(m2)
	b.addFunc("_nv_gpu_validate_mig_gb202", m2Off, len(m2))

	// 6. Blackwell MIG M3 (mig-skyline)
	b.padText(16)
	var m3 []byte
	if is620 {
		m3 = append(m3, 0x48, 0x89, 0x87, 0x70, 0x02, 0x00, 0x00) // mov %rax, 0x270(%rdi)
		m3 = append(m3, 0xb8, 0x06, 0x00, 0x00, 0x00)             // mov $0x06, %eax
		m3 = append(m3, 0x48, 0xc7, 0xc2, 0x00, 0x00, 0x00, 0x00) // mov $fn, %rdx
		m3 = append(m3, 0x48, 0x89, 0x87, 0x78, 0x02, 0x00, 0x00, 0xc3)
	} else {
		m3 = append(m3, 0x48, 0x89, 0xb7, 0x68, 0x02, 0x00, 0x00) // mov %rsi, 0x268(%rdi)
		m3 = append(m3, 0x48, 0x85, 0xc0, 0x0f, 0x85, 0x0c, 0x00, 0x00, 0x00)
		m3 = append(m3, 0x48, 0xc7, 0x87, 0x70, 0x02, 0x00, 0x00, 0, 0, 0, 0, 0xc3)
		// target at +12 from end of jne: stores 0x270(%rdi)
		m3 = append(m3, 0x48, 0xc7, 0x87, 0x70, 0x02, 0x00, 0x00, 0, 0, 0, 0, 0xc3)
		m3 = append(m3, bytes.Repeat([]byte{0x90}, 0x20)...)
	}
	m3Off := b.addText(m3)
	b.addFunc("_nv_grmgr_functable", m3Off, len(m3))

	// 7. Blackwell MIG M4 (mig-gb206-table, R620 ONLY!)
	if is620 {
		b.padText(16)
		gb205Off := b.addText(append([]byte(nil), migGB205SpanLeaf...))
		gb205Sym := b.addFunc("_nv_migmgr_span_gb205", gb205Off, len(migGB205SpanLeaf))

		b.padText(16)
		var m4 []byte
		m4 = append(m4, 0xf3, 0x0f, 0x1e, 0xfa)
		gb205BBRel := len(m4)
		m4 = append(m4, 0x48, 0xc7, 0x87, 0x90, 0x01, 0x00, 0x00, 0, 0, 0, 0) // movq $gb205, 0x190(%rdi)
		m4 = append(m4, 0xc3, 0x90, 0x90)
		m4 = append(m4, 0x66, 0x85, 0xf6, 0x0f, 0x85, 0x20, 0x00, 0x00, 0x00) // test %si,%si; jne assert
		m4 = append(m4, 0x48, 0xc7, 0x87, 0x90, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0xc3)
		m4Off := b.addText(m4)
		b.addRelaText(uint64(m4Off+gb205BBRel+7), elf.R_X86_64_32S, gb205Sym, 0)
		b.addFunc("_nv_migmgr_functable", m4Off, len(m4))
	}

	// 8. Blackwell MIG M5v2 (mig-ugpu-mask, R620 ONLY! Replaces dropped 89B/115B M5a/M5b)
	if is620 {
		b.padText(16)
		var m5v2 []byte
		m5v2 = append(m5v2, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
		ugpu2Tgt := len(m5v2)
		m5v2 = append(m5v2, 0xc3, 0x90, 0x90, 0x90) // 2-uGPU HAL bind target
		m5v2 = append(m5v2,
			0x89, 0xf2, // mov %esi, %edx
			0xb9, 0xfa, 0x00, 0x00, 0x00, // mov $0xfa, %ecx  (M5v2: fa -> 02)
			0x83, 0xe2, 0x1f, // and $0x1f, %edx
			0x48, 0x0f, 0xa3, 0xd1, // bt %rdx, %rcx
			0x0f, 0x83, // jae ugpu2Tgt
		)
		jaeDisp := int32(ugpu2Tgt - (len(m5v2) + 4))
		m5v2 = binary.LittleEndian.AppendUint32(m5v2, uint32(jaeDisp))
		m5v2 = append(m5v2, 0xc3)
		m5v2Off := b.addText(m5v2)
		b.addFunc("_nv_grmgr_ugpu_functable", m5v2Off, len(m5v2))
	}

	// 8b. Blackwell MIG M6 (mig-swizzid-skip, R620 ONLY!)
	if is620 {
		b.padText(16)
		var m6 []byte
		m6 = append(m6, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
		outerLoop := len(m6)
		m6 = append(m6, 0x90, 0x90, 0x90, 0x90) // outer loop body placeholder
		contHdr := len(m6)
		m6 = append(m6,
			0x48, 0x83, 0x45, 0x18, 0x01, // addq $0x1, 0x18(%rbp)
			0x48, 0x8b, 0x45, 0x18, // mov  0x18(%rbp), %rax
			0x48, 0x39, 0x45, 0x40, // cmp  %rax, 0x40(%rbp)
			0x0f, 0x82, // jb   outerLoop
		)
		jbDisp := int32(outerLoop - (len(m6) + 4))
		m6 = binary.LittleEndian.AppendUint32(m6, uint32(jbDisp))
		m6 = append(m6, 0x90, 0x90, 0x90, 0x90) // loop body before _nv041198rm return check
		m6 = append(m6,
			0x41, 0x89, 0xc4, // mov  %eax, %r12d
			0x85, 0xc0, // test %eax, %eax
			0x0f, 0x85, // jne  abortBlk (filled below)
		)
		m6JneRelPos := len(m6)
		m6 = append(m6, 0, 0, 0, 0)
		m6 = append(m6,
			0x8b, 0x8d, 0x98, 0x00, 0x00, 0x00, // mov  0x98(%rbp), %ecx
			0x85, 0xc9, // test %ecx, %ecx
			0x74, 0x0b, // je   +0xb
			0x48, 0x83, 0x7d, 0x18, 0x00, // cmpq $0, 0x18(%rbp)
			0x90, 0x90, 0x90, 0x90,
		)
		abortBlk := len(m6)
		binary.LittleEndian.PutUint32(m6[m6JneRelPos:m6JneRelPos+4], uint32(int32(abortBlk-(m6JneRelPos+4))))
		m6 = append(m6,
			0x89, 0xc2, // mov  %eax, %edx
			0xbe, 0x00, 0x10, 0x25, 0x02, // mov  $0x2251000, %esi
			0xbf, 0x96, 0x18, 0x0f, 0x0e, // mov  $0x0e0f1896, %edi
			0x31, 0xc0, // xor  %eax, %eax
			0x44, 0x89, 0xe6, // mov  %r12d, %esi
			0xc3, // ret
		)
		_ = contHdr
		m6Off := b.addText(m6)
		b.addFunc("_nv_migmgr_swizzid_loop", m6Off, len(m6))
	}

	// 8c. Blackwell MIG M7 (mig-smc-devid) + M8a (mig-gi-create) + M8b (mig-gi-delete) (R620 ONLY!)
	if is620 {
		// M7: kvgpumgrGetCreatableVgpuTypes with anchor mov $0x20b010de,%eax and pflagOff=0xdec
		b.padText(16)
		var m7 []byte
		m7 = append(m7, 0xf3, 0x0f, 0x1e, 0xfa)       // endbr64
		m7 = append(m7, 0xb8, 0xde, 0x10, 0xb0, 0x20) // mov $0x20b010de, %eax (anchor)
		m7 = append(m7, bytes.Repeat([]byte{0x90}, 0x1e)...)
		m7 = append(m7,
			0x8b, 0x43, 0xfc, // mov -0x4(%rbx), %eax
			0x41, 0x3b, 0x87, 0x64, 0x0e, 0x00, 0x00, // cmp 0xe64(%r15), %eax
			0x75, 0xe3, // jne -0x1d (M7: 75 e3 -> 90 90)
			0x48, 0x8b, 0x45, 0x78, // mov 0x78(%rbp), %rax
			0x8b, 0x80, 0xec, 0x0d, 0x00, 0x00, // mov 0xdec(%rax), %eax (pflagOff=0xdec)
			0x39, 0x03, // cmp %eax, (%rbx)
			0x75, 0xd5, // jne -0x2b
			0xc3,
		)
		m7Off := b.addText(m7)
		b.addFunc("_nv_kvgpumgr_get_creatable_vgpu_types", m7Off, len(m7))

		// M8 Reserve target: kvgpuMgrReserveVgpuPlacementInfoPerGI
		b.padText(16)
		var resFn []byte
		resFn = append(resFn, 0xf3, 0x0f, 0x1e, 0xfa)
		resFn = append(resFn, bytes.Repeat([]byte{0x90}, 0x20)...)
		resFn = append(resFn, 0x83, 0xf8, 0x04, 0x75, 0xe4, 0x41, 0xb9, 0x5b, 0x00, 0x00, 0x00, 0xc3)
		resFnOff := b.addText(resFn)
		b.addFunc("_nv_kvgpumgr_reserve_vgpu_placement_gi", resFnOff, len(resFn))

		// M8 Clear target: kvgpuMgrClearVgpuPlacementInfoPerGI (with 31 f6 within +0x30) + 2 decoys without 31 f6
		b.padText(16)
		var clrFn []byte
		clrFn = append(clrFn, 0xf3, 0x0f, 0x1e, 0xfa)
		clrFn = append(clrFn, bytes.Repeat([]byte{0x90}, 0x10)...)
		clrFn = append(clrFn, 0x83, 0xf9, 0x04, 0x75, 0xea, 0xb8, 0x5b, 0x00, 0x00, 0x00)
		clrFn = append(clrFn, 0x48, 0x83, 0xc4, 0x08, 0xc3, 0x89, 0xc8, 0x31, 0xf6, 0xc3)
		clrFnOff := b.addText(clrFn)
		b.addFunc("_nv_kvgpumgr_clear_vgpu_placement_gi", clrFnOff, len(clrFn))

		for di := 0; di < 2; di++ {
			b.padText(16)
			var dec []byte
			dec = append(dec, 0xf3, 0x0f, 0x1e, 0xfa)
			dec = append(dec, 0x83, 0xf9, 0x04, 0x75, 0xea, 0xb8, 0x5b, 0x00, 0x00, 0x00, 0x31, 0xc0, 0xc3)
			decOff := b.addText(dec)
			b.addFunc("_nv_kvgpumgr_clear_decoy_"+string(rune('0'+di)), decOff, len(dec))
		}

		// 5-byte dead stub (`endbr64; ret`) called on monolithic CPU-RM
		b.padText(16)
		deadStubOff := b.addText([]byte{0xf3, 0x0f, 0x1e, 0xfa, 0xc3})
		deadStubSym := b.addFunc("_nv_mig_dead_stub", deadStubOff, 5)

		// M8a: migmgrCreateGPUInstance
		b.padText(16)
		var m8a []byte
		m8a = append(m8a, 0xf3, 0x0f, 0x1e, 0xfa)
		m8aTarget := len(m8a)
		m8a = append(m8a, 0x31, 0xc0, 0xc3) // stock jmp target inside enclosing function
		m8a = append(m8a, bytes.Repeat([]byte{0x90}, 0x20)...)
		m8aSiteStart := len(m8a)
		m8a = append(m8a,
			0x48, 0x8b, 0x55, 0x60, // mov 0x60(%rbp), %rdx (untouched)
			0x4c, 0x89, 0xfe, // mov %r15, %rsi
			0x4c, 0x89, 0xe7, // mov %r12, %rdi
			0x44, 0x89, 0x45, 0x08, // mov %r8d, 0x8(%rbp)
			0xe8, 0x00, 0x00, 0x00, 0x00, // call deadStub (reloc at +0x0f)
			0x44, 0x8b, 0x45, 0x08, // mov 0x8(%rbp), %r8d
			0xe9, // jmp m8aTarget
		)
		m8aStockDisp := int32(m8aTarget - (len(m8a) + 4))
		m8a = binary.LittleEndian.AppendUint32(m8a, uint32(m8aStockDisp))
		m8a = append(m8a, 0x0f, 0x1f, 0x40, 0x00) // nopl 0x0(%rax)
		m8a = append(m8a, 0xc3)
		m8aOff := b.addText(m8a)
		b.addRelaText(uint64(m8aOff+m8aSiteStart+0x0f), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addFunc("_nv_migmgr_create_gi", m8aOff, len(m8a))

		// M8b: migmgrDeleteGPUInstance
		b.padText(16)
		var m8b []byte
		m8b = append(m8b, 0xf3, 0x0f, 0x1e, 0xfa)
		m8b = append(m8b, bytes.Repeat([]byte{0x90}, 0x10)...)
		m8bSiteStart := len(m8b)
		m8b = append(m8b,
			0x83, 0xf9, 0x08, 0x75, 0xe9, // cmp $8,%ecx; jne -0x17
			0x4c, 0x89, 0xfe, // mov %r15, %rsi
			0x4c, 0x89, 0xe7, // mov %r12, %rdi
			0xe8, 0x00, 0x00, 0x00, 0x00, // call deadStub (reloc at +0x0c)
			0xc3,
		)
		m8bOff := b.addText(m8b)
		b.addRelaText(uint64(m8bOff+m8bSiteStart+0x0c), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addFunc("_nv_migmgr_delete_gi", m8bOff, len(m8b))

		// M9: kmigmgrGetInstanceRefFromDevice + kmigmgrGetGPUInstanceInfo
		b.padText(16)
		var m9 []byte
		// +0x00..+0x3f: prologue + Site 1 (+0x1b) + null pRef + pKernelMIGManager load (+0x39)
		m9 = append(m9,
			0xf3, 0x0f, 0x1e, 0xfa, // +0x00 endbr64
			0x41, 0x55, 0x41, 0x54, 0x53, // +0x04 push r13/r12/rbx
			0x48, 0x83, 0xed, 0x30, // +0x09 sub $0x30, %rbp
			0x48, 0x89, 0xcb, // +0x0d mov %rcx, %rbx
			0x48, 0xc7, 0x45, 0x10, 0x00, 0x00, 0x00, 0x00, // +0x10 movq $0, 0x10(%rbp)
			0x48, 0x85, 0xc9, // +0x18 test %rcx, %rcx
			0x0f, 0x84, 0x67, 0x01, 0x00, 0x00, // +0x1b je +0x188 (Site 1)
			0x48, 0xc7, 0x01, 0x00, 0x00, 0x00, 0x00, // +0x21 movq $0, (%rcx)
			0x48, 0xc7, 0x41, 0x08, 0x00, 0x00, 0x00, 0x00, // +0x28 movq $0, 0x8(%rcx)
			0x48, 0x85, 0xff, // +0x30 test %rdi, %rdi
			0x0f, 0x84, 0x17, 0x01, 0x00, 0x00, // +0x33 je +0x150
			0x48, 0x8b, 0x87, 0x30, 0x23, 0x00, 0x00, // +0x39 mov 0x2330(%rdi), %rax
		)
		// Pad +0x40..+0x70
		m9 = append(m9, bytes.Repeat([]byte{0x90}, 0x71-len(m9))...)
		// +0x71..+0x80: Site 2 (+0x74)
		m9 = append(m9,
			0x48, 0x85, 0xd2, // +0x71 test %rdx, %rdx
			0x0f, 0x84, 0x46, 0x01, 0x00, 0x00, // +0x74 je +0x1c0 (Site 2)
			0x48, 0x8b, 0x82, 0x18, 0x01, 0x00, 0x00, // +0x7a mov 0x118(%rdx), %rax
		)
		// Pad +0x81..+0xa3
		m9 = append(m9, bytes.Repeat([]byte{0x90}, 0xa4-len(m9))...)
		// +0xa4..+0xd5: subdevice check + call gisubscription + Site 3 (+0xd0)
		m9 = append(m9,
			0x48, 0x8b, 0x45, 0x18, // +0xa4 mov 0x18(%rbp), %rax
			0x48, 0x85, 0xc0, // +0xa8 test %rax, %rax
			0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // +0xab je ...
			0x48, 0x8b, 0x80, 0x48, 0x01, 0x00, 0x00, // +0xb1 mov 0x148(%rax), %rax
			0x48, 0x8d, 0x55, 0x08, // +0xb8 lea 0x8(%rbp), %rdx
			0x4c, 0x89, 0xef, // +0xbc mov %r13, %rdi
			0x48, 0x8b, 0x40, 0x50, // +0xbf mov 0x50(%rax), %rax
			0x8b, 0x70, 0x20, // +0xc3 mov 0x20(%rax), %esi
			0xe8, 0x00, 0x00, 0x00, 0x00, // +0xc6 call gisubscription
			0x41, 0x89, 0xc4, // +0xcb mov %eax, %r12d
			0x85, 0xc0, // +0xce test %eax, %eax
			0x0f, 0x85, 0x80, 0x00, 0x00, 0x00, // +0xd0 jne +0x156 (Site 3)
		)
		// Pad +0xd6..+0x135
		m9 = append(m9, bytes.Repeat([]byte{0x90}, 0x136-len(m9))...)
		// +0x136..+0x149: epilogueEax (+0x140)
		m9 = append(m9,
			0x48, 0x89, 0x03, // +0x136 mov %rax, (%rbx)
			0x44, 0x89, 0xe0, // +0x139 mov %r12d, %eax
			0x48, 0x89, 0x53, 0x08, // +0x13c mov %rdx, 0x8(%rbx)
			0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x48, 0x83, 0xc5, 0x30, 0xc3, // +0x140 epilogueEax
		)
		// Pad +0x14a..+0x14f
		m9 = append(m9, bytes.Repeat([]byte{0x90}, 0x150-len(m9))...)
		// +0x150..+0x162: epilogueR12 (+0x156)
		m9 = append(m9,
			0x41, 0xbc, 0x40, 0x00, 0x00, 0x00, // +0x150 mov $0x40, %r12d
			0x5b, 0x44, 0x89, 0xe0, 0x41, 0x5c, 0x41, 0x5d, 0x48, 0x83, 0xc5, 0x30, 0xc3, // +0x156 epilogueR12
		)
		// Pad +0x163..+0x167
		m9 = append(m9, bytes.Repeat([]byte{0x90}, 0x168-len(m9))...)
		// +0x168..+0x180: tailPre anchor (25B)
		m9 = append(m9,
			0x48, 0x8b, 0x45, 0x08,
			0x48, 0xc7, 0x45, 0x28, 0x00, 0x00, 0x00, 0x00,
			0x48, 0x8b, 0x80, 0x40, 0x01, 0x00, 0x00,
			0x48, 0x89, 0x45, 0x20,
			0xeb, 0xa0,
		)
		// +0x181..+0x1ef: 111-byte dead-assert tail (Site 4) with 4 PC32 call relocs
		m9 = append(m9,
			0x0f, 0x1f, 0x80, 0x00, 0x00, 0x00, 0x00, // +0x181 nopl 0x0(%rax)
			0xbe, 0x00, 0x00, 0x31, 0x0d, // +0x188 assert1
			0xbf, 0x1a, 0xb8, 0xbe, 0x0e, // mov $0xebeb81a, %edi
			0x31, 0xc0, // xor %eax, %eax
			0x41, 0xbc, 0x1f, 0x00, 0x00, 0x00, // mov $0x1f, %r12d
			0xe8, 0x00, 0x00, 0x00, 0x00, // +0x19a call reloc1 (+0x19b)
			0xbf, 0x31, 0x0d, 0x00, 0x00,
			0xe8, 0x00, 0x00, 0x00, 0x00, // +0x1a4 call reloc2 (+0x1a5)
			0x5b, 0x44, 0x89, 0xe0, 0x41, 0x5c, 0x41, 0x5d, 0x48, 0x83, 0xc5, 0x30, 0xc3,
			0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00,
			0xbe, 0x00, 0x00, 0x39, 0x0d, // +0x1c0 assert2
			0xbf, 0x1a, 0xb8, 0xbe, 0x0e,
			0x31, 0xc0,
			0x41, 0xbc, 0x1f, 0x00, 0x00, 0x00,
			0xe8, 0x00, 0x00, 0x00, 0x00, // +0x1d2 call reloc3 (+0x1d3)
			0xbf, 0x39, 0x0d, 0x00, 0x00,
			0xe8, 0x00, 0x00, 0x00, 0x00, // +0x1dc call reloc4 (+0x1dd)
			0xe9, 0x70, 0xff, 0xff, 0xff, // jmp epilogueR12
			0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00,
		)
		m9Off := b.addText(m9)
		b.addRelaText(uint64(m9Off+0x19b), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addRelaText(uint64(m9Off+0x1a5), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addRelaText(uint64(m9Off+0x1d3), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addRelaText(uint64(m9Off+0x1dd), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addFunc("_nv_kmigmgr_get_instance_ref_from_device", m9Off, len(m9)-10)

		b.padText(16)
		giInfo := []byte{
			0xf3, 0x0f, 0x1e, 0xfa, // endbr64
			0xb8, 0x1f, 0x00, 0x00, 0x00, // mov $0x1f, %eax
			0x83, 0xfa, 0x0e, // cmp $0xe, %edx
			0x77, 0x38, // ja +0x38
			0x48, 0x8d, 0x86, 0x38, 0x02, 0x00, 0x00, // lea 0x238(%rsi), %rax
			0x48, 0x81, 0xc6, 0x38, 0x77, 0x00, 0x00, // add $0x7738, %rsi
			0x80, 0xb8, 0x08, 0x0e, 0x00, 0x00, 0x00, // cmpb $0, 0xe08(%rax)
			0x3b, 0x90, 0xe8, 0x0d, 0x00, 0x00, // cmp 0xde8(%rax), %edx
			0x48, 0x05, 0xa0, 0x0e, 0x00, 0x00, // add $0xea0, %rax
			0x48, 0x89, 0x01, 0x31, 0xc0, 0xc3, // mov %rax, (%rcx); xor %eax,%eax; ret
		}
		giInfoOff := b.addText(giInfo)
		b.addFunc("_nv_kmigmgr_get_gpu_instance_info", giInfoOff, len(giInfo))

		// M10 (mig-rollback-status) in migmgrSetMIGState:
		b.padText(16)
		logSym := b.addUndef("_nv_mig_log_fn")
		allocSym := b.addUndef("_nv_mig_alloc_fn")
		thunkSym := b.addUndef("__x86_indirect_thunk_rax")
		var m10 []byte
		m10 = append(m10,
			0xf3, 0x0f, 0x1e, 0xfa, // endbr64
			0x41, 0x57, 0x41, 0x56, 0x41, 0x55, 0x41, 0x54, 0x53,
			0x48, 0x83, 0xed, 0x70, // sub $0x70, %rbp
		)
		// Entry prefix + Site 1 (jne enableTarget)
		m10 = append(m10, migRollbackEntryPrefix...)
		m10Site1Rel := len(m10)
		m10 = append(m10, 0x0f, 0x85, 0, 0, 0, 0) // jne enableTarget
		// disableTarget -> jmpTarget1
		m10 = append(m10, 0x90, 0x90)
		m10Jmp1Rel := len(m10)
		m10 = append(m10, migRollbackJmp1TargetSig...)
		m10 = append(m10, 0, 0, 0, 0) // call disp
		// jmpTarget2
		m10 = append(m10, 0x80, 0x7d, 0x08, 0x00, 0x0f, 0x84, 0x10, 0x00, 0x00, 0x00)
		m10Jmp2Rel := len(m10)
		m10 = append(m10, 0x80, 0x7d, 0x1c, 0x00, 0x0f, 0x84, 0x08, 0x00, 0x00, 0x00)
		// Site 2 window (mov 0x1e0(%rsi), %rax; call thunk; mov %eax,%r15d; test %eax,%eax; je; cmp $0x10006,%eax; je)
		m10 = append(m10, 0x48, 0x8b, 0x86, 0xe0, 0x01, 0x00, 0x00)
		m10ChkCall := len(m10) + 1
		m10 = append(m10, 0xe8, 0, 0, 0, 0)
		m10 = append(m10, 0x41, 0x89, 0xc7, 0x85, 0xc0) // Site 2 (5B)
		m10 = append(m10, 0x0f, 0x84, 0x10, 0x00, 0x00, 0x00)
		m10 = append(m10, 0x3d, 0x06, 0x00, 0x01, 0x00)
		m10 = append(m10, 0x0f, 0x84, 0x05, 0x00, 0x00, 0x00)
		m10 = append(m10, 0xc3)
		// enableTarget + 0xf8 alloc anchor
		m10EnableRel := len(m10)
		m10 = append(m10, migRollbackEnableTargetSig...)
		m10 = append(m10, 0, 0, 0, 0) // call disp
		m10AllocRel := len(m10)
		m10 = append(m10, migRollbackAllocSig...)
		// Init-cave block (Site 3)
		m10InitLogCall := len(m10) + 15
		m10 = append(m10, migRollbackInitCavePrefix...)
		m10Site3Rel := len(m10)
		m10 = append(m10, 0xba, 0xb1, 0x0c, 0x00, 0x00, 0x44, 0x89, 0xf6, 0xbf, 0x04, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		m10 = append(m10, 0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00)
		// Check-cave block (Site 4)
		m10ChkLogCall := len(m10) + 15
		m10 = append(m10, migRollbackCheckCavePrefix...)
		m10Site4Rel := len(m10)
		m10 = append(m10, 0xba, 0x49, 0x0c, 0x00, 0x00, 0x44, 0x89, 0xf6, 0xbf, 0x04, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9, 0, 0, 0, 0)
		m10 = append(m10, 0x66, 0x0f, 0x1f, 0x44, 0x00, 0x00)
		// Patch stock relative jumps inside m10
		le.PutUint32(m10[m10Site1Rel+2:m10Site1Rel+6], uint32(int32(m10EnableRel-(m10Site1Rel+6))))
		le.PutUint32(m10[m10Site3Rel+19:m10Site3Rel+23], uint32(int32(m10Jmp1Rel-(m10Site3Rel+23))))
		le.PutUint32(m10[m10Site4Rel+19:m10Site4Rel+23], uint32(int32(m10Jmp2Rel-(m10Site4Rel+23))))
		m10Off := b.addText(m10)
		b.addRelaText(uint64(m10Off+m10ChkCall), elf.R_X86_64_PC32, thunkSym, -4)
		b.addRelaText(uint64(m10Off+m10AllocRel+14), elf.R_X86_64_PC32, allocSym, -4)
		b.addRelaText(uint64(m10Off+m10InitLogCall), elf.R_X86_64_PC32, logSym, -4)
		b.addRelaText(uint64(m10Off+m10Site3Rel+14), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addRelaText(uint64(m10Off+m10ChkLogCall), elf.R_X86_64_PC32, logSym, -4)
		b.addRelaText(uint64(m10Off+m10Site4Rel+14), elf.R_X86_64_PC32, deadStubSym, -4)
		b.addFunc("_nv_migmgr_set_mig_state", m10Off, len(m10))
	}

	// 9. het-shortfall (Unified R580 + R620) in kvgpumgrSetSupportedPlacementIds
	b.padText(16)
	var hs []byte
	hs = append(hs, 0xf3, 0x0f, 0x1e, 0xfa) // endbr64
	if is620 {
		// 620 shape: vmmuMin=%rbx, totalVmmu=%r12, flag offset 0x134c41
		hs = append(hs,
			0x48, 0xf7, 0xda, // neg %rdx
			0x48, 0x21, 0xd3, // and %rdx, %rbx
			0x4c, 0x89, 0xe2, // mov %r12, %rdx
			0x4c, 0x01, 0xc0, // add %r8, %rax
			0x48, 0x0f, 0xaf, 0xd1, // imul %rcx, %rdx
			0x48, 0x29, 0xd8, // sub %rbx, %rax
			0x48, 0x39, 0xd0, // cmp %rdx, %rax
			0x0f, 0x82, 0x08, 0x00, 0x00, 0x00, // jb +8
		)
	} else {
		// 580 shape: vmmuMin=%r12, totalVmmu=%r14, flag offset 0x134c39
		hs = append(hs,
			0x48, 0xf7, 0xda, // neg %rdx
			0x49, 0x21, 0xd4, // and %rdx, %r12
			0x4c, 0x89, 0xf2, // mov %r14, %rdx
			0x4c, 0x01, 0xc0, // add %r8, %rax
			0x48, 0x0f, 0xaf, 0xd1, // imul %rcx, %rdx
			0x4c, 0x29, 0xe0, // sub %r12, %rax
			0x48, 0x39, 0xd0, // cmp %rdx, %rax
			0x0f, 0x82, 0x08, 0x00, 0x00, 0x00, // jb +8
		)
	}
	hs = append(hs, bytes.Repeat([]byte{0x90}, 8)...) // fallthrough
	// jb target block: NV_PRINTF kernel_vgpu_mgr.c file-ID + clear heterogeneousTimesliceSizesSupported
	hs = append(hs, 0xbf, 0xd9, 0xf4, 0x0b, 0x0e) // mov $0x0e0bf4d9, %edi
	if is620 {
		hs = append(hs, 0xc6, 0x84, 0x07, 0x41, 0x4c, 0x13, 0x00, 0x00) // movb $0, 0x134c41(%rdi,%rax,1)
	} else {
		hs = append(hs, 0xc6, 0x83, 0x39, 0x4c, 0x13, 0x00, 0x00) // movb $0, 0x134c39(%rbx)
	}
	hs = append(hs, 0xc3)
	hsOff := b.addText(hs)
	b.addFunc("_nv_kvgpumgr_set_supported_placement_ids", hsOff, len(hs))
}

func buildFullSyntheticV060(major int) []byte {
	return buildFullSyntheticV060Opts(major, true)
}

func buildFullSyntheticV060Opts(major int, includeD2b bool) []byte {
	b := newRelBuilder()
	// Emit baseline rows EXCEPT vf-count (addSyntheticV060Rows provides kbifCacheVFInfo_TU102
	// which satisfies BOTH vf-count and vf-count-cfg cleanly without duplicate hits).
	b.padText(16)
	if major >= 620 {
		sOff := b.addText(append([]byte(nil), schedulerCode620...))
		b.addFunc("_nv_sched_cb", sOff, len(schedulerCode620))
	} else {
		// Reuse 580 scheduler from elfpatch_test.go helper? Build minimal 620/580 baseline via relBuilder.
		// Build a 6-byte scheduler on 580 synthetic (schedulerWidth accepts both 2B and 6B).
		sOff := b.addText(append([]byte(nil), schedulerCode620...))
		b.addFunc("_nv_sched_cb", sOff, len(schedulerCode620))
	}

	b.padText(16)
	vgxSym := b.addUndef("os_is_vgx_hyper")
	roGate := b.addRodataStr(gateRejectString)
	roSym := b.addSym(synthSym{name: ".rodata", typ: elf.STT_SECTION, bind: elf.STB_LOCAL, shndx: 0xff00})
	var gate []byte
	gate = append(gate, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x75, 0x02, 0x90, 0xc3)
	strOff := len(gate)
	gate = append(gate, 0x48, 0xc7, 0xc7, 0, 0, 0, 0, 0xc3)
	gOff := b.addText(gate)
	b.addRelaText(uint64(gOff+1), elf.R_X86_64_PC32, vgxSym, -4)
	b.addRelaText(uint64(gOff+strOff+3), elf.R_X86_64_32S, roSym, int64(roGate))
	b.addFunc("rm_is_supported_device", gOff, len(gate))

	b.padText(16)
	var pl []byte
	if major >= 620 {
		pl = append([]byte(nil), placementCode620...)
	} else {
		pl = append([]byte(nil), placementCode580...)
	}
	pl[10] = 0x45
	pl[14] = 0x00
	plOff := b.addText(pl)
	b.addFunc("_nv_placement", plOff, len(pl))

	b.padText(16)
	var sl []byte
	if major >= 620 {
		sl = append(sl, slotCode620...)
		gspRel := len(sl)
		binary.LittleEndian.PutUint32(sl[2:6], uint32(gspRel-6))
		sl = append(sl, slotGsp620...)
		sl = append(sl, bytes.Repeat([]byte{0x90}, int(slotShapes[1].arm)-len(slotGsp620))...)
		sl = append(sl, slotFormulaStock...)
	} else {
		sl = append(sl, slotCode580...)
		gspRel := len(sl)
		binary.LittleEndian.PutUint32(sl[2:6], uint32(gspRel-6))
		sl = append(sl, slotGsp580...)
		sl = append(sl, bytes.Repeat([]byte{0x90}, int(slotShapes[0].arm)-len(slotGsp580))...)
		sl = append(sl, slotFormulaStock...)
	}
	slOff := b.addText(sl)
	b.addFunc("_nv_slot", slOff, len(sl))

	b.padText(16)
	ac := append([]byte(nil), acceptCode...)
	ac[3], ac[12], ac[29] = 0x10, 0x18, 0x10
	acOff := b.addText(ac)
	b.addFunc("_nv_type_accept", acOff, len(ac))

	if major >= 620 {
		b.padText(16)
		caOff := b.addText(append([]byte(nil), configAcceptCode...))
		b.addFunc("_nv_cfg_accept", caOff, len(configAcceptCode))
	}

	b.padText(16)
	dispStubOff := b.addText([]byte{0xc3})
	dispStubSym := b.addFunc("_nv_disp_stub", dispStubOff, 1)
	b.padText(8)
	d39 := append([]byte(nil), idx39Code...)
	d39Off := b.addText(d39)
	b.addRelaText(uint64(d39Off+idx39CallOffset+1), elf.R_X86_64_PC32, dispStubSym, -4)
	b.addFunc("_nv_disp_idx39", d39Off, len(d39))

	addSyntheticV060Rows(b, major, includeD2b)
	if major >= 620 {
		addSyntheticP2P(b)
		addSyntheticConsumerPF(b, layoutR62070, false)
		addSyntheticV065CPURM(b, layoutR62070)
	} else {
		addSyntheticConsumerPF(b, layoutR580, true)
		addSyntheticV065CPURM(b, layoutR580)
	}
	return b.build()
}

func TestV060NewRowsSynthetic620And580(t *testing.T) {
	// 1. R620 full feature set (vf-count-cfg + display + LiveMigration + DCUnlocks + BlackwellMIG + P2P cross).
	stock620 := buildFullSyntheticV060(620)
	plan620 := PatchPlan{
		Major:           620,
		NeedVFCount:     true, // must be superseded by VFCountCfg
		VFCountCfg:      true,
		KeepBootDisplay: true,
		LiveMigration:   true,
		DCUnlocks:       true,
		BlackwellMIG:    true,
		HetShortfall:    true,
		P2P:             "cross",
	}
	res620, err := PatchObject(stock620, plan620)
	if err != nil {
		t.Fatalf("PatchObject(620 full v060): %v", err)
	}
	if err := CompareText(stock620, res620.Data, res620.Sites); err != nil {
		t.Fatalf("CompareText(620 full v060): %v", err)
	}

	// Ensure vf-count-cfg superseded legacy vf-count.
	sawCfg := false
	for _, s := range res620.Sites {
		if s.Name == "vf-count" {
			t.Fatalf("VFCountCfg=true must supersede legacy vf-count")
		}
		if s.Name == "vf-count-cfg" {
			sawCfg = true
			if s.Width != 1 || !bytes.Equal(s.OldBytes, []byte{0x38}) || !bytes.Equal(s.NewBytes, []byte{0x70}) {
				t.Fatalf("620 vf-count-cfg = %+v, want 1B 38->70", s)
			}
		}
	}
	if !sawCfg {
		t.Fatalf("missing vf-count-cfg site in 620 result")
	}

	// Verify InspectRow stock=false / patched=true for every new row on 620.
	rows620 := []string{
		"vf-count-cfg", "vgpu-live-migration",
		"dc-info-tesla", "dc-bw-atomics", "dc-bw-cto", "dc-brand-quadro", "dc-gr-ws-caps",
		"mig-gpu-prop", "mig-validate", "mig-skyline", "mig-gb206-table", "mig-ugpu-mask", "mig-swizzid-skip",
		"mig-smc-devid", "mig-gi-create", "mig-gi-delete", "mig-vf-gi-fallback", "mig-rollback-status",
		"het-shortfall",
	}
	for _, row := range rows620 {
		s0, err := InspectRow(stock620, row)
		if err != nil || s0.Patched {
			t.Fatalf("620 InspectRow(%s) stock: site=%+v err=%v", row, s0, err)
		}
		s1, err := InspectRow(res620.Data, row)
		if err != nil || !s1.Patched {
			t.Fatalf("620 InspectRow(%s) patched: site=%+v err=%v", row, s1, err)
		}
		if row == "mig-gi-create" || row == "mig-gi-delete" || row == "mig-rollback-status" {
			if s0.RelaOffset == 0 || s1.RelaOffset != s0.RelaOffset {
				t.Fatalf("620 %s RelaOffset mismatch: stock=0x%x patched=0x%x", row, s0.RelaOffset, s1.RelaOffset)
			}
			origInfo := binary.LittleEndian.Uint64(stock620[s0.RelaOffset+8 : s0.RelaOffset+16])
			newInfo := binary.LittleEndian.Uint64(res620.Data[s0.RelaOffset+8 : s0.RelaOffset+16])
			if elf.R_X86_64(elf.R_TYPE64(origInfo)) != elf.R_X86_64_PC32 ||
				elf.R_X86_64(elf.R_TYPE64(newInfo)) != elf.R_X86_64_NONE ||
				elf.R_SYM64(origInfo) != elf.R_SYM64(newInfo) {
				t.Fatalf("620 %s reloc transition failed: orig=0x%x new=0x%x", row, origInfo, newInfo)
			}
		}
		if row == "mig-vf-gi-fallback" {
			if len(s0.RelaOffsets) != 4 || len(s1.RelaOffsets) != 4 {
				t.Fatalf("620 %s RelaOffsets count: stock=%d patched=%d, want 4", row, len(s0.RelaOffsets), len(s1.RelaOffsets))
			}
			for ri := 0; ri < 4; ri++ {
				roff := s0.RelaOffsets[ri]
				if s1.RelaOffsets[ri] != roff {
					t.Fatalf("620 %s RelaOffsets[%d] mismatch: stock=0x%x patched=0x%x", row, ri, roff, s1.RelaOffsets[ri])
				}
				origInfo := binary.LittleEndian.Uint64(stock620[roff+8 : roff+16])
				newInfo := binary.LittleEndian.Uint64(res620.Data[roff+8 : roff+16])
				if elf.R_X86_64(elf.R_TYPE64(origInfo)) != elf.R_X86_64_PC32 ||
					elf.R_X86_64(elf.R_TYPE64(newInfo)) != elf.R_X86_64_NONE ||
					elf.R_SYM64(origInfo) != elf.R_SYM64(newInfo) {
					t.Fatalf("620 %s reloc[%d] transition failed: orig=0x%x new=0x%x", row, ri, origInfo, newInfo)
				}
			}
		}
	}
	// Verify R620 MIG total is exact 256 bytes (M1:1 + M2:2 + M3:1 + M4:4 + M5v2:1 + M6:4 + M7:2 + M8a:28 + M8b:11 + M9:129 + M10:73).
	migBytes620 := 0
	for _, s := range res620.Sites {
		if strings.HasPrefix(s.Name, "mig-") {
			migBytes620 += s.Width
		}
	}
	if migBytes620 != 256 {
		t.Fatalf("620 total MIG bytes = %d, want 256 (M1..M4 + M5v2 + M6 + M7 + M8a + M8b + M9 + M10)", migBytes620)
	}

	// 2. R580 full feature set (vf-count-cfg + display + LiveMigration + DCUnlocks + BlackwellMIG; no M4/M5v2, no P2P).
	stock580 := buildFullSyntheticV060(580)
	plan580 := PatchPlan{
		Major:           580,
		VFCountCfg:      true,
		KeepBootDisplay: true,
		LiveMigration:   true,
		DCUnlocks:       true,
		BlackwellMIG:    true,
		HetShortfall:    true,
	}
	res580, err := PatchObject(stock580, plan580)
	if err != nil {
		t.Fatalf("PatchObject(580 full v060): %v", err)
	}
	if err := CompareText(stock580, res580.Data, res580.Sites); err != nil {
		t.Fatalf("CompareText(580 full v060): %v", err)
	}
	// Verify R580 MIG total is exact 6 bytes (M1:2 + M2:2 + M3:2).
	migBytes580 := 0
	for _, s := range res580.Sites {
		if strings.HasPrefix(s.Name, "mig-") {
			migBytes580 += s.Width
		}
	}
	if migBytes580 != 6 {
		t.Fatalf("580 total MIG bytes = %d, want 6 (580-M1..M3)", migBytes580)
	}

	// Verify dynamic M2 jump displacement (eb 36 on early 580 synthetic vs eb 2e on 620 synthetic).
	sM2_580, err := InspectRow(stock580, "mig-validate")
	if err != nil || !bytes.Equal(sM2_580.NewBytes, []byte{0xeb, 0x36}) {
		t.Fatalf("580 mig-validate NewBytes = %x err=%v, want eb36", sM2_580.NewBytes, err)
	}
	sM2_620, err := InspectRow(stock620, "mig-validate")
	if err != nil || !bytes.Equal(sM2_620.NewBytes, []byte{0xeb, 0x2e}) {
		t.Fatalf("620 mig-validate NewBytes = %x err=%v, want eb2e", sM2_620.NewBytes, err)
	}

	// Verify R620-only M4, M5v2, M6 & M9 fail closed on R580.
	if _, err := InspectRow(stock580, "mig-gb206-table"); err == nil {
		t.Fatalf("mig-gb206-table must fail closed on R580")
	}
	if _, err := InspectRow(stock580, "mig-ugpu-mask"); err == nil {
		t.Fatalf("mig-ugpu-mask must fail closed on R580")
	}
	if _, err := InspectRow(stock580, "mig-swizzid-skip"); err == nil {
		t.Fatalf("mig-swizzid-skip must fail closed on R580")
	}
	if _, err := InspectRow(stock580, "mig-vf-gi-fallback"); err == nil {
		t.Fatalf("mig-vf-gi-fallback must fail closed on R580")
	}

	// Verify InspectRow stock=false / patched=true for every 580 new row.
	rows580 := []string{
		"vf-count-cfg", "vgpu-live-migration",
		"dc-info-tesla", "dc-bw-atomics", "dc-bw-cto", "dc-brand-quadro", "dc-gr-ws-caps",
		"mig-gpu-prop", "mig-validate", "mig-skyline",
		"het-shortfall",
	}
	for _, row := range rows580 {
		s0, err := InspectRow(stock580, row)
		if err != nil || s0.Patched {
			t.Fatalf("580 InspectRow(%s) stock: site=%+v err=%v", row, s0, err)
		}
		s1, err := InspectRow(res580.Data, row)
		if err != nil || !s1.Patched {
			t.Fatalf("580 InspectRow(%s) patched: site=%+v err=%v", row, s1, err)
		}
	}

	// 3. Older R580 (< 580.178.04) without WAR 5656465: InspectRow(dc-bw-cto) fails closed,
	// while PatchObject(Major: 580, DCUnlocks: true) skips dc-bw-cto cleanly and patches D1/D2/D3/D4.
	stock580Early := buildFullSyntheticV060Opts(580, false)
	if _, err := InspectRow(stock580Early, "dc-bw-cto"); err == nil {
		t.Fatalf("early 580 InspectRow(dc-bw-cto) must fail closed when absent")
	}
	res580Early, err := PatchObject(stock580Early, plan580)
	if err != nil {
		t.Fatalf("PatchObject(early 580 without dc-bw-cto): %v", err)
	}
	if err := CompareText(stock580Early, res580Early.Data, res580Early.Sites); err != nil {
		t.Fatalf("CompareText(early 580): %v", err)
	}
	for _, s := range res580Early.Sites {
		if s.Name == "dc-bw-cto" {
			t.Fatalf("early 580 without WAR 5656465 must not emit dc-bw-cto site")
		}
	}

	// 4. On R620+, dc-bw-cto is mandatory: PatchObject MUST fail closed if absent.
	stock620NoD2b := buildFullSyntheticV060Opts(620, false)
	if _, err := PatchObject(stock620NoD2b, plan620); err == nil || !strings.Contains(err.Error(), "dc-bw-cto") {
		t.Fatalf("620 PatchObject without dc-bw-cto must fail closed, got %v", err)
	}

	// 5. Fail-closed check for dc-gr-ws-caps when target MAXCLIPS=8 store is missing,
	//    or when grInitCaps bit-2 immediate is corrupted or half-patched.
	badD4 := append([]byte(nil), stock620...)
	sD4, err := InspectRow(stock620, "dc-gr-ws-caps")
	if err != nil {
		t.Fatalf("InspectRow(dc-gr-ws-caps): %v", err)
	}
	if len(sD4.extraSites) != 1 || sD4.extraSites[0].Name != "dc-gr-ws-caps-nocaps4" || sD4.extraSites[0].Width != 1 {
		t.Fatalf("dc-gr-ws-caps missing nocaps4 sub-site: %+v", sD4)
	}
	rel32 := int32(binary.LittleEndian.Uint32(badD4[sD4.FileOffset+2 : sD4.FileOffset+6]))
	d4TgtOff := int64(sD4.FileOffset) + 6 + int64(rel32)
	badD4[d4TgtOff+6] = 0x04 // corrupt movl $0x8 -> $0x4
	if _, err := InspectRow(badD4, "dc-gr-ws-caps"); err == nil {
		t.Fatalf("corrupted dc-gr-ws-caps target MAXCLIPS=8 must fail closed")
	}
	badD4Imm := append([]byte(nil), stock620...)
	badD4Imm[sD4.extraSites[0].FileOffset] = 0x07
	if _, err := InspectRow(badD4Imm, "dc-gr-ws-caps"); err == nil {
		t.Fatalf("corrupted dc-gr-ws-caps-nocaps4 immediate must fail closed")
	}
	halfD4 := append([]byte(nil), stock620...)
	copy(halfD4[sD4.FileOffset:sD4.FileOffset+2], []byte{0x90, 0xe9})
	if _, err := InspectRow(halfD4, "dc-gr-ws-caps"); err == nil || !strings.Contains(err.Error(), "inconsistent patch state") {
		t.Fatalf("half-patched dc-gr-ws-caps must fail closed, got %v", err)
	}

	// 6. Fail-closed checks for mig-swizzid-skip (M6): corrupted abort target or missing continue header.
	sM6, err := InspectRow(stock620, "mig-swizzid-skip")
	if err != nil || sM6.Patched || sM6.Width != 4 {
		t.Fatalf("InspectRow(mig-swizzid-skip) stock: site=%+v err=%v", sM6, err)
	}
	badM6Abort := append([]byte(nil), stock620...)
	m6Rel := int32(binary.LittleEndian.Uint32(badM6Abort[sM6.FileOffset : sM6.FileOffset+4]))
	m6AbortOff := int64(sM6.FileOffset) + 4 + int64(m6Rel)
	badM6Abort[m6AbortOff+8] = 0x00 // corrupt NV_PRINTF file-ID 0x0e0f1896
	if _, err := InspectRow(badM6Abort, "mig-swizzid-skip"); err == nil || !strings.Contains(err.Error(), "0x0e0f1896") {
		t.Fatalf("corrupted mig-swizzid-skip abort target must fail closed, got %v", err)
	}
	badM6Cont := append([]byte(nil), stock620...)
	m6NewRel := int32(binary.LittleEndian.Uint32(sM6.NewBytes))
	m6ContOff := int64(sM6.FileOffset) + 4 + int64(m6NewRel)
	badM6Cont[m6ContOff+4] = 0x02 // corrupt addq $1 -> $2 in loop-continue header
	if _, err := InspectRow(badM6Cont, "mig-swizzid-skip"); err == nil || !strings.Contains(err.Error(), "loop-continue header") {
		t.Fatalf("corrupted mig-swizzid-skip loop-continue header must fail closed, got %v", err)
	}

	// 7. Fail-closed checks for mig-gi-create (M8a) and mig-gi-delete (M8b):
	//    corrupted dead stub, partially-edited reloc, and CompareText with simulated
	//    linker-resolved stock PC32 displacements.
	sM8a, err := InspectRow(stock620, "mig-gi-create")
	if err != nil || sM8a.Patched || sM8a.Width != 28 || sM8a.RelaOffset == 0 {
		t.Fatalf("InspectRow(mig-gi-create) stock: site=%+v err=%v", sM8a, err)
	}
	sM8b, err := InspectRow(stock620, "mig-gi-delete")
	if err != nil || sM8b.Patched || sM8b.Width != 11 || sM8b.RelaOffset == 0 {
		t.Fatalf("InspectRow(mig-gi-delete) stock: site=%+v err=%v", sM8b, err)
	}

	// 7a. Partially-patched state (stock code bytes with R_X86_64_NONE reloc) fails closed.
	for _, tc := range []struct {
		name string
		site *PatchSite
	}{
		{"mig-gi-create", sM8a},
		{"mig-gi-delete", sM8b},
	} {
		partStock := append([]byte(nil), stock620...)
		rInfo := binary.LittleEndian.Uint64(partStock[tc.site.RelaOffset+8 : tc.site.RelaOffset+16])
		binary.LittleEndian.PutUint64(partStock[tc.site.RelaOffset+8:tc.site.RelaOffset+16], elf.R_INFO(elf.R_SYM64(rInfo), uint32(elf.R_X86_64_NONE)))
		if _, err := InspectRow(partStock, tc.name); err == nil {
			t.Fatalf("%s stock bytes with R_X86_64_NONE reloc must fail closed", tc.name)
		}

		// Patched code bytes with R_X86_64_PC32 reloc still intact must fail closed.
		partPatched := append([]byte(nil), res620.Data...)
		binary.LittleEndian.PutUint64(partPatched[tc.site.RelaOffset+8:tc.site.RelaOffset+16], rInfo)
		if _, err := InspectRow(partPatched, tc.name); err == nil || !strings.Contains(err.Error(), "R_X86_64_NONE") {
			t.Fatalf("%s patched bytes with PC32 reloc must fail closed, got %v", tc.name, err)
		}
	}

	// 7b. Non-dead stub (first 5 bytes != endbr64; ret) fails closed for both M8a and M8b.
	obj620, err := openTextObj(stock620, true)
	if err != nil {
		t.Fatalf("openTextObj(stock620): %v", err)
	}
	stubSym, ok := obj620.findNamedFunc("_nv_mig_dead_stub")
	if !ok {
		t.Fatalf("synthetic _nv_mig_dead_stub not found")
	}
	badStub := append([]byte(nil), stock620...)
	badStub[obj620.textOff+stubSym.value+4] = 0x90 // corrupt ret -> nop
	if _, err := InspectRow(badStub, "mig-gi-create"); err == nil || !strings.Contains(err.Error(), "dead stub") {
		t.Fatalf("mig-gi-create with non-dead stub must fail closed, got %v", err)
	}
	if _, err := InspectRow(badStub, "mig-gi-delete"); err == nil || !strings.Contains(err.Error(), "dead stub") {
		t.Fatalf("mig-gi-delete with non-dead stub must fail closed, got %v", err)
	}

	// 7c. CompareText against simulated linked stock nvidia.ko where linker resolved
	//     M8a/M8b/M9 PC32 call displacements to non-zero bytes must still PASS.
	sM9, err := InspectRow(stock620, "mig-vf-gi-fallback")
	if err != nil || sM9.Patched || sM9.Width != 111 || len(sM9.RelaOffsets) != 4 {
		t.Fatalf("InspectRow(mig-vf-gi-fallback) stock: site=%+v err=%v", sM9, err)
	}
	linkedStock := append([]byte(nil), stock620...)
	copy(linkedStock[sM8a.FileOffset+11:sM8a.FileOffset+15], []byte{0x12, 0x34, 0x56, 0x78})
	copy(linkedStock[sM8b.FileOffset+7:sM8b.FileOffset+11], []byte{0x9a, 0xbc, 0xde, 0xf0})
	// Simulate linker resolving all 4 PC32 call relocs inside M9's 111B tail.
	for _, relOff := range []uint64{0x1a, 0x24, 0x52, 0x5c} {
		copy(linkedStock[sM9.FileOffset+relOff:sM9.FileOffset+relOff+4], []byte{0xaa, 0xbb, 0xcc, 0xdd})
	}
	if err := CompareText(linkedStock, res620.Data, res620.Sites); err != nil {
		t.Fatalf("CompareText with linker-resolved stock M8a/M8b/M9 PC32 bytes failed: %v", err)
	}

	// 8. Fail-closed checks for mig-vf-gi-fallback (M9):
	//    partial site edit (Site 1 patched while tail stock), partial reloc edit.
	partM9Site := append([]byte(nil), stock620...)
	copy(partM9Site[sM9.extraSites[0].FileOffset:sM9.extraSites[0].FileOffset+6], sM9.extraSites[0].NewBytes)
	if _, err := InspectRow(partM9Site, "mig-vf-gi-fallback"); err == nil || !strings.Contains(err.Error(), "partly edited") {
		t.Fatalf("mig-vf-gi-fallback partial site edit must fail closed, got %v", err)
	}
	partM9RelStock := append([]byte(nil), stock620...)
	m9R0 := sM9.RelaOffsets[0]
	m9R0Info := binary.LittleEndian.Uint64(partM9RelStock[m9R0+8 : m9R0+16])
	binary.LittleEndian.PutUint64(partM9RelStock[m9R0+8:m9R0+16], elf.R_INFO(elf.R_SYM64(m9R0Info), uint32(elf.R_X86_64_NONE)))
	if _, err := InspectRow(partM9RelStock, "mig-vf-gi-fallback"); err == nil || !strings.Contains(err.Error(), "R_X86_64_PC32") {
		t.Fatalf("mig-vf-gi-fallback stock with zeroed reloc must fail closed, got %v", err)
	}
	partM9RelPatched := append([]byte(nil), res620.Data...)
	binary.LittleEndian.PutUint64(partM9RelPatched[m9R0+8:m9R0+16], m9R0Info)
	if _, err := InspectRow(partM9RelPatched, "mig-vf-gi-fallback"); err == nil || !strings.Contains(err.Error(), "R_X86_64_NONE") {
		t.Fatalf("mig-vf-gi-fallback patched with PC32 reloc must fail closed, got %v", err)
	}

	// 11. M10 (mig-rollback-status) fail-closed checks: partial site edit and reloc-state mismatch.
	sM10, err := InspectRow(stock620, "mig-rollback-status")
	if err != nil || sM10.Patched || sM10.Width != 29 || sM10.RelaOffset == 0 || len(sM10.extraSites) != 3 {
		t.Fatalf("InspectRow(mig-rollback-status) unexpected: site=%+v err=%v", sM10, err)
	}
	partM10Site := append([]byte(nil), stock620...)
	copy(partM10Site[sM10.extraSites[1].FileOffset:sM10.extraSites[1].FileOffset+6], sM10.extraSites[1].NewBytes)
	if _, err := InspectRow(partM10Site, "mig-rollback-status"); err == nil || !strings.Contains(err.Error(), "partly edited") {
		t.Fatalf("mig-rollback-status partial site edit must fail closed, got %v", err)
	}
	partM10RelStock := append([]byte(nil), stock620...)
	m10R0 := sM10.RelaOffset
	m10Info := binary.LittleEndian.Uint64(partM10RelStock[m10R0+8 : m10R0+16])
	binary.LittleEndian.PutUint64(partM10RelStock[m10R0+8:m10R0+16], elf.R_INFO(elf.R_SYM64(m10Info), uint32(elf.R_X86_64_NONE)))
	if _, err := InspectRow(partM10RelStock, "mig-rollback-status"); err == nil || !strings.Contains(err.Error(), "relocation:") {
		t.Fatalf("mig-rollback-status stock with NONE reloc must fail closed, got %v", err)
	}
	partM10RelPatched := append([]byte(nil), res620.Data...)
	binary.LittleEndian.PutUint64(partM10RelPatched[m10R0+8:m10R0+16], m10Info)
	if _, err := InspectRow(partM10RelPatched, "mig-rollback-status"); err == nil || !strings.Contains(err.Error(), "R_X86_64_NONE") {
		t.Fatalf("mig-rollback-status patched with PC32 reloc must fail closed, got %v", err)
	}
	if _, err := InspectRow(badStub, "mig-rollback-status"); err == nil || !strings.Contains(err.Error(), "dead stub") {
		t.Fatalf("mig-rollback-status with non-dead stub must fail closed, got %v", err)
	}
}

func TestHetShortfallSyntheticCompatAndFailClosed(t *testing.T) {
	// 1. Default HetShortfall=false preserves exact PatchsetHash and leaves het-shortfall stock.
	stock620 := buildFullSyntheticV060(620)
	resDefault, err := PatchObject(stock620, PatchPlan{Major: 620, NeedVFCount: true})
	if err != nil {
		t.Fatalf("PatchObject(default): %v", err)
	}
	resFalse, err := PatchObject(stock620, PatchPlan{Major: 620, NeedVFCount: true, HetShortfall: false})
	if err != nil {
		t.Fatalf("PatchObject(HetShortfall=false): %v", err)
	}
	if resDefault.PatchsetHash != resFalse.PatchsetHash {
		t.Fatalf("HetShortfall=false changed PatchsetHash: %s != %s", resDefault.PatchsetHash, resFalse.PatchsetHash)
	}
	if s, err := InspectRow(resDefault.Data, "het-shortfall"); err != nil || s.Patched {
		t.Fatalf("het-shortfall should remain stock when HetShortfall=false: site=%+v err=%v", s, err)
	}

	// 2. HetShortfall=true patches exact stock jb rel32 -> 6x NOP and changes PatchsetHash.
	resTrue, err := PatchObject(stock620, PatchPlan{Major: 620, NeedVFCount: true, HetShortfall: true})
	if err != nil {
		t.Fatalf("PatchObject(HetShortfall=true): %v", err)
	}
	if resTrue.PatchsetHash == resDefault.PatchsetHash {
		t.Fatalf("HetShortfall=true must change PatchsetHash")
	}
	if err := CompareText(stock620, resTrue.Data, resTrue.Sites); err != nil {
		t.Fatalf("CompareText(HetShortfall=true): %v", err)
	}
	sStock, err := InspectRow(stock620, "het-shortfall")
	if err != nil || sStock.Patched || sStock.Width != 6 || !bytes.Equal(sStock.OldBytes, []byte{0x0f, 0x82, 0x08, 0x00, 0x00, 0x00}) || !bytes.Equal(sStock.NewBytes, hetShortfallPatched) {
		t.Fatalf("stock InspectRow(het-shortfall) = %+v err=%v", sStock, err)
	}
	sPatched, err := InspectRow(resTrue.Data, "het-shortfall")
	if err != nil || !sPatched.Patched {
		t.Fatalf("patched InspectRow(het-shortfall) = %+v err=%v", sPatched, err)
	}

	// 3. Fail closed when vmmuMin register mismatches between `and` and `sub`.
	badReg := append([]byte(nil), stock620...)
	// Window starts 22 bytes before sStock.FileOffset; byte 16..18 is `sub %rbx, %rax` (`48 29 d8`).
	// Flip sub source reg from %rbx (d8) to %rcx (c8) -> mismatch!
	badReg[sStock.FileOffset-22+18] = 0xc8
	if _, err := InspectRow(badReg, "het-shortfall"); err == nil || !strings.Contains(err.Error(), "register mismatch") {
		t.Fatalf("mismatched vmmuMin register must fail closed, got %v", err)
	}

	// 4. Fail closed when jb target lacks NV_PRINTF file-ID 0x0e0bf4d9.
	badTarget := append([]byte(nil), stock620...)
	// jb target is at sStock.FileOffset + 6 + 8; overwrite file-ID byte.
	badTarget[sStock.FileOffset+6+8+1] = 0x00
	if _, err := InspectRow(badTarget, "het-shortfall"); err == nil || !strings.Contains(err.Error(), "0x0e0bf4d9") {
		t.Fatalf("missing NV_PRINTF file-ID at jb target must fail closed, got %v", err)
	}

	// 5. Fail closed when jb target does not clear heterogeneousTimesliceSizesSupported.
	badFlag := append([]byte(nil), stock620...)
	// Overwrite 0x134c41 displacement byte in movb $0, 0x134c41(%rdi,%rax,1).
	badFlag[sStock.FileOffset+6+8+5+3] = 0x99
	if _, err := InspectRow(badFlag, "het-shortfall"); err == nil || !strings.Contains(err.Error(), "heterogeneousTimesliceSizesSupported") {
		t.Fatalf("missing heterogeneousTimesliceSizesSupported clear must fail closed, got %v", err)
	}
}

func TestSkipBinarySchedulerOmitsSchedulerAndChangesHash(t *testing.T) {
	for _, major := range []int{580, 620} {
		stock := buildFullSyntheticV060(major)

		basePlan := PatchPlan{Major: major, NeedVFCount: true}
		skipPlan := PatchPlan{Major: major, NeedVFCount: true, SkipBinaryScheduler: true}

		rowsBase, err := PlanRows(basePlan)
		if err != nil {
			t.Fatalf("PlanRows(%d base): %v", major, err)
		}
		rowsSkip, err := PlanRows(skipPlan)
		if err != nil {
			t.Fatalf("PlanRows(%d skip): %v", major, err)
		}
		hasRow := func(rows []string, name string) bool {
			for _, r := range rows {
				if r == name {
					return true
				}
			}
			return false
		}
		if !hasRow(rowsBase, "scheduler") {
			t.Fatalf("PlanRows(%d base) missing scheduler: %v", major, rowsBase)
		}
		if hasRow(rowsSkip, "scheduler") {
			t.Fatalf("PlanRows(%d skip) must omit scheduler: %v", major, rowsSkip)
		}
		if len(rowsSkip) != len(rowsBase)-1 {
			t.Fatalf("PlanRows(%d) len mismatch: base=%d skip=%d", major, len(rowsBase), len(rowsSkip))
		}

		resBase, err := PatchObject(stock, basePlan)
		if err != nil {
			t.Fatalf("PatchObject(%d base): %v", major, err)
		}
		resSkip, err := PatchObject(stock, skipPlan)
		if err != nil {
			t.Fatalf("PatchObject(%d skip): %v", major, err)
		}
		if resBase.PatchsetHash == resSkip.PatchsetHash {
			t.Fatalf("major %d: SkipBinaryScheduler=true must change PatchsetHash", major)
		}
		for _, s := range resSkip.Sites {
			if s.Name == "scheduler" {
				t.Fatalf("major %d: SkipBinaryScheduler=true must not include scheduler site", major)
			}
		}
		if err := CompareText(stock, resSkip.Data, resSkip.Sites); err != nil {
			t.Fatalf("CompareText(%d skip): %v", major, err)
		}
		schedSite, err := InspectRow(resSkip.Data, "scheduler")
		if err != nil || schedSite.Patched {
			t.Fatalf("major %d: scheduler row must remain stock when SkipBinaryScheduler=true: site=%+v err=%v", major, schedSite, err)
		}
	}
}

func TestV060RealBinaries12CorpusOfflineProof(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run 12-binary corpus proof against local stock NVIDIA objects")
	}

	type corpusEntry struct {
		version string
		major   int
		hasD2b  bool
		path    string
		sha256  string
	}
	corpus := []corpusEntry{
		{"580.65.05", 580, false, filepath.Join(corpusDir, "x580.65.05", "kernel", "nvidia", "nv-kernel.o_binary"), "19780e1db838b4731cde8deaaaf38dc611d9a02199acd182f504cc64610cc0fe"},
		{"580.82.02", 580, false, filepath.Join(corpusDir, "x580.82.02", "kernel", "nvidia", "nv-kernel.o_binary"), "c49d3a3a3d3a11d337a0940d1f6b65a9f995e32cf050588aa78173228062feaf"},
		{"580.105.06", 580, false, filepath.Join(corpusDir, "x580.105.06", "kernel", "nvidia", "nv-kernel.o_binary"), "719f9f1af4456d4b4d7a24d1d6af920c8333a5c22b9cdef60bd5a9b8dccc1889"},
		{"580.126.08", 580, false, filepath.Join(corpusDir, "x580.126.08", "kernel", "nvidia", "nv-kernel.o_binary"), "a74be3ca8f251cb1b209297bdcac3fcb9ec6522b604b2923683f3d99976fb898"},
		{"580.159.01", 580, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel", "nvidia", "nv-kernel.o_binary"), "4e3abe645b6873ed478adea6a06c6955352ff06186849edeea536c9630596449"},
		{"580.159.03", 580, false, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid", "kernel", "nvidia", "nv-kernel.o_binary"), "5222cab5724ee4c1eaf3595f8cda6156af7f48fcc7c9bde0f5e0de047869fbcd"},
		{"580.178.04", 580, true, filepath.Join(corpusDir, "nv-kernel.o_binary.580.178.04"), "5269a23ffba19a17fe16f076463e7ad4151254659441d1711bee6c6221ff6f4b"},
		{"580.178.05", 580, true, filepath.Join(corpusDir, "x580.178.05", "kernel", "nvidia", "nv-kernel.o_binary"), "586900dbeddae9a5063e52dd7c9a6f0ef6afb3760e93806d64824f50b1a0fd88"},
		{"580.196.09", 580, true, filepath.Join(corpusDir, "x580.196.09", "kernel", "nvidia", "nv-kernel.o_binary"), "33daa92badb21badf97a2377cea509be1fcbf2184fdc9eced65ab384473fbf81"},
		{"620.70.04", 620, true, filepath.Join(corpusDir, "x620", "kernel", "nvidia", "nv-kernel.o_binary"), "39aa9c0bebc328fe15390b993d632b217c11130eff987fece755796a3792da1b"},
		{"620.70.06", 620, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid", "kernel", "nvidia", "nv-kernel.o_binary"), "e70a8b30dde8f47a274883efd6a9f28f8cb5e12711b38a047daccc40c8863157"},
		{"620.73.04", 620, true, filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel", "nvidia", "nv-kernel.o_binary"), "3b16c18819b76a1e0a3bf9ee70b3f5d40e0a65f399ae623f236aa2757ce347b5"},
	}

	shaHex := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	for _, c := range corpus {
		c := c
		t.Run(c.version, func(t *testing.T) {
			raw, err := os.ReadFile(c.path)
			if err != nil {
				t.Fatalf("read %s: %v", c.path, err)
			}
			if got := shaHex(raw); got != c.sha256 {
				t.Fatalf("%s sha256 = %s, want %s", c.version, got, c.sha256)
			}

			// 1. Legacy vf-count must still locate uniquely on stock.
			if sVF, err := InspectRow(raw, "vf-count"); err != nil || sVF.Patched {
				t.Fatalf("%s legacy vf-count inspect: site=%+v err=%v", c.version, sVF, err)
			}

			// 2. Apply ALL applicable rows simultaneously!
			plan := PatchPlan{
				Major:           c.major,
				VFCountCfg:      true,
				KeepBootDisplay: true,
				LiveMigration:   true,
				DCUnlocks:       true,
				BlackwellMIG:    true,
				HetShortfall:    true,
			}
			if c.major >= 620 {
				plan.P2P = "cross"
			}
			res, err := PatchObject(raw, plan)
			if err != nil {
				t.Fatalf("%s PatchObject(full v0.6.0): %v", c.version, err)
			}

			// 3. CompareText verifies exact byte-for-byte delta and 0 unexpected edits / overlaps.
			if err := CompareText(raw, res.Data, res.Sites); err != nil {
				t.Fatalf("%s CompareText: %v", c.version, err)
			}

			// 4. Verify 0 .rela.text overlaps for every non-reloc-zeroing site.
			obj, err := openTextObj(raw, true)
			if err != nil {
				t.Fatalf("%s openTextObj: %v", c.version, err)
			}
			for _, s := range res.Sites {
				if s.hasRelas() {
					continue
				}
				if err := checkNoRelocOverlap(obj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("%s reloc overlap: %v", c.version, err)
				}
			}

			// 5. Inspect EVERY applied row on stock (Patched=false) and patched (Patched=true).
			rows := []string{
				"scheduler", "module-gate", "vf-count-cfg", "ada-placement", "ada-slot",
				"type-table-accept", "display-idx39", "vgpu-live-migration",
				"dc-info-tesla", "dc-bw-atomics", "dc-brand-quadro", "dc-gr-ws-caps",
				"mig-gpu-prop", "mig-validate", "mig-skyline",
				"het-shortfall",
			}
			if c.hasD2b {
				rows = append(rows, "dc-bw-cto")
			} else if _, err := InspectRow(raw, "dc-bw-cto"); err == nil {
				t.Fatalf("%s dc-bw-cto must fail closed on pre-580.178.04", c.version)
			}
			if c.major >= 620 {
				rows = append(rows, "config-accept", "mig-gb206-table", "mig-ugpu-mask", "mig-swizzid-skip", "mig-smc-devid", "mig-gi-create", "mig-gi-delete", "mig-vf-gi-fallback", "mig-rollback-status")
				rows = append(rows, P2PCrossGenRows...)
			} else {
				// Confirm R620-only M4, M5v2, M6, M9 & M10 fail closed on R580.
				if _, err := InspectRow(raw, "mig-gb206-table"); err == nil {
					t.Fatalf("%s mig-gb206-table must fail closed on R580", c.version)
				}
				if _, err := InspectRow(raw, "mig-ugpu-mask"); err == nil {
					t.Fatalf("%s mig-ugpu-mask must fail closed on R580", c.version)
				}
				if _, err := InspectRow(raw, "mig-swizzid-skip"); err == nil {
					t.Fatalf("%s mig-swizzid-skip must fail closed on R580", c.version)
				}
				if _, err := InspectRow(raw, "mig-vf-gi-fallback"); err == nil {
					t.Fatalf("%s mig-vf-gi-fallback must fail closed on R580", c.version)
				}
				if _, err := InspectRow(raw, "mig-rollback-status"); err == nil {
					t.Fatalf("%s mig-rollback-status must fail closed on R580", c.version)
				}
			}

			migBytes := 0
			for _, s := range res.Sites {
				if strings.HasPrefix(s.Name, "mig-") {
					migBytes += s.Width
				}
			}
			wantMigBytes := 6
			if c.major >= 620 {
				wantMigBytes = 256
			}
			if migBytes != wantMigBytes {
				t.Fatalf("%s total MIG bytes = %d, want %d", c.version, migBytes, wantMigBytes)
			}

			patchedObj, err := openTextObj(res.Data, true)
			if err != nil {
				t.Fatalf("%s openTextObj(patched): %v", c.version, err)
			}
			// Verify reloc-zeroing sites have zero remaining active relocations in patchedObj.
			for _, s := range res.Sites {
				if !s.hasRelas() {
					continue
				}
				if err := checkNoRelocOverlap(patchedObj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("%s patched reloc overlap for %s: %v", c.version, s.Name, err)
				}
			}
			var d2bSite, d4Site, m5v2Site, m6Site, m7Site, m8aSite, m8bSite, m9Site, m10Site *PatchSite
			for _, r := range rows {
				s0, err := locateObjectRow(obj, r)
				if err != nil || s0.Patched {
					t.Fatalf("%s stock locate(%s): site=%+v err=%v", c.version, r, s0, err)
				}
				switch r {
				case "dc-bw-cto":
					d2bSite = s0
				case "dc-gr-ws-caps":
					d4Site = s0
				case "mig-ugpu-mask":
					m5v2Site = s0
				case "mig-swizzid-skip":
					m6Site = s0
				case "mig-smc-devid":
					m7Site = s0
				case "mig-gi-create":
					m8aSite = s0
				case "mig-gi-delete":
					m8bSite = s0
				case "mig-vf-gi-fallback":
					m9Site = s0
				case "mig-rollback-status":
					m10Site = s0
				}
				s1, err := locateObjectRow(patchedObj, r)
				if err != nil || !s1.Patched {
					t.Fatalf("%s patched locate(%s): site=%+v err=%v", c.version, r, s1, err)
				}
			}

			if c.version == "620.70.04" {
				if d4Site == nil || len(d4Site.extraSites) != 1 || d4Site.extraSites[0].Name != "dc-gr-ws-caps-nocaps4" ||
					d4Site.extraSites[0].TextOffset != 0x5c251c || d4Site.extraSites[0].FileOffset != 0x5c255c ||
					hex.EncodeToString(d4Site.extraSites[0].OldBytes) != "06" || hex.EncodeToString(d4Site.extraSites[0].NewBytes) != "02" {
					t.Fatalf("620.70.04 D4 nocaps4 sub-site mismatch: %+v", d4Site)
				}
				if m7Site.TextOffset != 0xdc1e3 || hex.EncodeToString(m7Site.NewBytes) != "9090" {
					t.Fatalf("620.70.04 M7 mismatch: text=0x%x new=%x", m7Site.TextOffset, m7Site.NewBytes)
				}
				const wantM8a = "f682ec0d0000e0740a8b334c89e7e8d9d5a2ff4531c0e968feffff90"
				if m8aSite.TextOffset != 0x6ad134 || hex.EncodeToString(m8aSite.NewBytes) != wantM8a || m8aSite.RelaOffset == 0 {
					t.Fatalf("620.70.04 M8a mismatch: text=0x%x rela=0x%x new=%x want=%s", m8aSite.TextOffset, m8aSite.RelaOffset, m8aSite.NewBytes, wantM8a)
				}
				const wantM8b = "4489f64c89e7e8ce9aa3ff"
				if m8bSite.TextOffset != 0x6a17f7 || hex.EncodeToString(m8bSite.NewBytes) != wantM8b || m8bSite.RelaOffset == 0 {
					t.Fatalf("620.70.04 M8b mismatch: text=0x%x rela=0x%x new=%x want=%s", m8bSite.TextOffset, m8bSite.RelaOffset, m8bSite.NewBytes, wantM8b)
				}
				const wantM9Tail = "b81f000000ebb8488b7518488bb660010000488b86f0000000488b88e0010000e3b38b511c488bbee8000000488bb730230000488d4d20e88302000085c07595488b45204889034805600100006a085980b83801000000750a480590010000e2efeb044889430831c0e951ffffff90"
				if m9Site == nil || m9Site.TextOffset != 0x68d341 || hex.EncodeToString(m9Site.NewBytes) != wantM9Tail || len(m9Site.RelaOffsets) != 4 || len(m9Site.extraSites) != 3 {
					t.Fatalf("620.70.04 M9 tail mismatch: site=%+v", m9Site)
				}
				if m9Site.extraSites[0].TextOffset != 0x68d1db || hex.EncodeToString(m9Site.extraSites[0].OldBytes) != "0f8467010000" || hex.EncodeToString(m9Site.extraSites[0].NewBytes) != "0f8460010000" {
					t.Fatalf("620.70.04 M9 Site 1 mismatch: %+v", m9Site.extraSites[0])
				}
				if m9Site.extraSites[1].TextOffset != 0x68d234 || hex.EncodeToString(m9Site.extraSites[1].OldBytes) != "0f8446010000" || hex.EncodeToString(m9Site.extraSites[1].NewBytes) != "0f8407010000" {
					t.Fatalf("620.70.04 M9 Site 2 mismatch: %+v", m9Site.extraSites[1])
				}
				if m9Site.extraSites[2].TextOffset != 0x68d290 || hex.EncodeToString(m9Site.extraSites[2].OldBytes) != "0f8580000000" || hex.EncodeToString(m9Site.extraSites[2].NewBytes) != "0f85b2000000" {
					t.Fatalf("620.70.04 M9 Site 3 mismatch: %+v", m9Site.extraSites[2])
				}
				if m10Site == nil || m10Site.Function != "_nv041327rm" || m10Site.TextOffset != 0x6a341b || m10Site.Width != 29 || m10Site.RelaOffset == 0 || len(m10Site.extraSites) != 3 {
					t.Fatalf("620.70.04 M10 mismatch: %+v", m10Site)
				}
				if m10Site.extraSites[0].TextOffset != 0x6a2eaf || m10Site.extraSites[0].Width != 33 || m10Site.extraSites[0].RelaOffset == 0 {
					t.Fatalf("620.70.04 M10 init-cave mismatch: %+v", m10Site.extraSites[0])
				}
				if m10Site.extraSites[1].TextOffset != 0x6a2615 || m10Site.extraSites[1].Width != 6 || m10Site.extraSites[2].TextOffset != 0x6a2851 || m10Site.extraSites[2].Width != 5 {
					t.Fatalf("620.70.04 M10 entry/check mismatch: %+v / %+v", m10Site.extraSites[1], m10Site.extraSites[2])
				}
				// 11-byte datacenter and workstation delta verification:
				w2Site, err := locateObjectRow(obj, "dc-w2-present-pace")
				if err != nil || w2Site.TextOffset != 0x6001b9 || w2Site.FileOffset != 0x6001f9 || hex.EncodeToString(w2Site.OldBytes) != "7465" || hex.EncodeToString(w2Site.NewBytes) != "9090" {
					t.Fatalf("620.70.04 W2 mismatch: site=%+v err=%v", w2Site, err)
				}
				d5Site, err := locateObjectRow(obj, "dc-nvenc-unlimited")
				if err != nil || d5Site.TextOffset != 0x5a70e2 || d5Site.FileOffset != 0x5a7122 || hex.EncodeToString(d5Site.OldBytes) != "0fb680bc5b0000" || hex.EncodeToString(d5Site.NewBytes) != "b0019090909090" {
					t.Fatalf("620.70.04 D5 mismatch: site=%+v err=%v", d5Site, err)
				}
				d6Site, err := locateObjectRow(obj, "dc-cuda-p0-clocks")
				if err != nil || d6Site.TextOffset != 0x8be684 || d6Site.FileOffset != 0x8be6c4 || hex.EncodeToString(d6Site.OldBytes) != "74" || hex.EncodeToString(d6Site.NewBytes) != "eb" {
					t.Fatalf("620.70.04 D6 mismatch: site=%+v err=%v", d6Site, err)
				}
			}

			d2bMsg := "absent(<580.178.04)"
			if d2bSite != nil {
				d2bMsg = "fn=" + d2bSite.Function + " text=" + hexFmt(d2bSite.TextOffset) + " file=" + hexFmt(d2bSite.FileOffset) + " " + hex.EncodeToString(d2bSite.OldBytes) + "->" + hex.EncodeToString(d2bSite.NewBytes)
			}
			m5v2Msg := "R620-only"
			if m5v2Site != nil {
				m5v2Msg = "fn=" + m5v2Site.Function + " text=" + hexFmt(m5v2Site.TextOffset) + " file=" + hexFmt(m5v2Site.FileOffset) + " " + hex.EncodeToString(m5v2Site.OldBytes) + "->" + hex.EncodeToString(m5v2Site.NewBytes)
			}
			m6Msg := "R620-only"
			if m6Site != nil {
				m6Msg = "fn=" + m6Site.Function + " text=" + hexFmt(m6Site.TextOffset) + " file=" + hexFmt(m6Site.FileOffset) + " " + hex.EncodeToString(m6Site.OldBytes) + "->" + hex.EncodeToString(m6Site.NewBytes)
			}
			m789Msg := "R620-only"
			if m7Site != nil && m8aSite != nil && m8bSite != nil && m9Site != nil {
				m789Msg = "M7=" + m7Site.Function + "@" + hexFmt(m7Site.TextOffset) + ":" + hex.EncodeToString(m7Site.NewBytes) +
					" M8a=" + m8aSite.Function + "@" + hexFmt(m8aSite.TextOffset) + "(rela=" + hexFmt(m8aSite.RelaOffset) + "):" + hex.EncodeToString(m8aSite.NewBytes) +
					" M8b=" + m8bSite.Function + "@" + hexFmt(m8bSite.TextOffset) + "(rela=" + hexFmt(m8bSite.RelaOffset) + "):" + hex.EncodeToString(m8bSite.NewBytes) +
					" M9=" + m9Site.Function + "@" + hexFmt(m9Site.TextOffset) + "(4relas,4sites,129B)"
			}
			if d4Site == nil || len(d4Site.extraSites) != 1 || d4Site.extraSites[0].Name != "dc-gr-ws-caps-nocaps4" {
				t.Fatalf("%s D4 missing dc-gr-ws-caps-nocaps4 sub-site: %+v", c.version, d4Site)
			}
			if c.version == "580.159.01" {
				if d4Site.extraSites[0].TextOffset != 0x61624c || d4Site.extraSites[0].FileOffset != 0x61628c {
					t.Fatalf("580.159.01 D4 nocaps4 sub-site mismatch: %+v", d4Site.extraSites[0])
				}
				w2Site, err := locateObjectRow(obj, "dc-w2-present-pace")
				if err != nil || w2Site.FileOffset != 0x661569 || hex.EncodeToString(w2Site.OldBytes) != "7435" || hex.EncodeToString(w2Site.NewBytes) != "9090" {
					t.Fatalf("580.159.01 W2 mismatch: site=%+v err=%v", w2Site, err)
				}
				d5Site, err := locateObjectRow(obj, "dc-nvenc-unlimited")
				if err != nil || d5Site.FileOffset != 0x5fdac2 || hex.EncodeToString(d5Site.OldBytes) != "0fb680656d0000" || hex.EncodeToString(d5Site.NewBytes) != "b0019090909090" {
					t.Fatalf("580.159.01 D5 mismatch: site=%+v err=%v", d5Site, err)
				}
				d6Site, err := locateObjectRow(obj, "dc-cuda-p0-clocks")
				if err != nil || d6Site.FileOffset != 0x88c3d4 || hex.EncodeToString(d6Site.OldBytes) != "74" || hex.EncodeToString(d6Site.NewBytes) != "eb" {
					t.Fatalf("580.159.01 D6 mismatch: site=%+v err=%v", d6Site, err)
				}
			}

			// 6. Consumer-PF Pack (CF-01..CF-10, CF-29): verify 1/1 unique, CompareText clean,
			//    0 remaining active reloc overlaps, idempotent re-inspect, and BOTH orderings
			//    of CF-01 (swrl-overrun-guard) + CF-03 (swrl-pf-maxcount).
			cpfRows := DeduplicateRows(rows, ConsumerPFBaselineRows(), ConsumerPFDisplayRows())
			cpfRes, err := PatchObjectRows(raw, plan, cpfRows)
			if err != nil {
				t.Fatalf("%s PatchObjectRows(full + consumer-pf): %v", c.version, err)
			}
			if err := CompareText(raw, cpfRes.Data, cpfRes.Sites); err != nil {
				t.Fatalf("%s CompareText(full + consumer-pf): %v", c.version, err)
			}
			cpfPatchedObj, err := openTextObj(cpfRes.Data, true)
			if err != nil {
				t.Fatalf("%s openTextObj(consumer-pf patched): %v", c.version, err)
			}
			for _, s := range cpfRes.Sites {
				if !s.hasRelas() {
					continue
				}
				if err := checkNoRelocOverlap(cpfPatchedObj, s.TextOffset, s.Width, s.Name); err != nil {
					t.Fatalf("%s consumer-pf patched reloc overlap for %s: %v", c.version, s.Name, err)
				}
			}
			for _, r := range DeduplicateRows(ConsumerPFBaselineRows(), ConsumerPFDisplayRows()) {
				if r == "p2p-vgx-bar1" && c.major < 620 && hasR580StaticBar1WithoutVGX(obj) {
					continue
				}
				s0, err := locateObjectRow(obj, r)
				if err != nil || s0.Patched {
					t.Fatalf("%s stock locate(%s): site=%+v err=%v", c.version, r, s0, err)
				}
				s1, err := locateObjectRow(cpfPatchedObj, r)
				if err != nil || !s1.Patched {
					t.Fatalf("%s patched locate(%s): site=%+v err=%v", c.version, r, s1, err)
				}
			}
			// Verify BOTH sequential orderings of CF-01 <-> CF-03.
			for _, pair := range [][2]string{
				{"swrl-overrun-guard", "swrl-pf-maxcount"},
				{"swrl-pf-maxcount", "swrl-overrun-guard"},
			} {
				step1, err := PatchObjectRows(raw, plan, []string{pair[0]})
				if err != nil {
					t.Fatalf("%s ordering %v step1: %v", c.version, pair, err)
				}
				step2, err := PatchObjectRows(step1.Data, plan, []string{pair[1]})
				if err != nil {
					t.Fatalf("%s ordering %v step2: %v", c.version, pair, err)
				}
				for _, r := range pair {
					sp, err := InspectRow(step2.Data, r)
					if err != nil || !sp.Patched {
						t.Fatalf("%s ordering %v re-inspect %s: site=%+v err=%v", c.version, pair, r, sp, err)
					}
				}
			}

			t.Logf("PASS %s: %d disjoint sites (+consumer-pf=%d sites, MIG=%dB, 0 reloc/byte overlaps) | D2b=%s | D4=fn=%s text=0x%x file=0x%x %x->%x + nocaps4=fn=%s text=0x%x file=0x%x %x->%x | M5v2=%s | M6=%s | %s",
				c.version, len(res.Sites), len(cpfRes.Sites), migBytes, d2bMsg, d4Site.Function, d4Site.TextOffset, d4Site.FileOffset, d4Site.OldBytes, d4Site.NewBytes, d4Site.extraSites[0].Function, d4Site.extraSites[0].TextOffset, d4Site.extraSites[0].FileOffset, d4Site.extraSites[0].OldBytes, d4Site.extraSites[0].NewBytes, m5v2Msg, m6Msg, m789Msg)
		})
	}
}

func hexFmt(v uint64) string {
	const digits = "0123456789abcdef"
	if v == 0 {
		return "0x0"
	}
	var buf [18]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v&0xf]
		v >>= 4
	}
	i -= 2
	buf[i] = '0'
	buf[i+1] = 'x'
	return string(buf[i:])
}
