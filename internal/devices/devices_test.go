package devices

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestParityWithCHeader parses ../../include/gs_devices.h and ../../include/gs_majors.h
// and verifies 100% parity on every device entry, generation, laptop flag, target,
// ID range, constant, and admitted major.
func TestParityWithCHeader(t *testing.T) {
	devicesHeaderPath := filepath.Join("..", "..", "include", "gs_devices.h")
	majorsHeaderPath := filepath.Join("..", "..", "include", "gs_majors.h")

	devBytes, err := os.ReadFile(devicesHeaderPath)
	if err != nil {
		t.Fatalf("read %s: %v", devicesHeaderPath, err)
	}
	majBytes, err := os.ReadFile(majorsHeaderPath)
	if err != nil {
		t.Fatalf("read %s: %v", majorsHeaderPath, err)
	}
	devText := string(devBytes)
	majText := string(majBytes)

	// 1. Verify constants in gs_devices.h.
	assertCDefineStr(t, devText, "GS_VERSION", Version)
	assertCDefineUint(t, devText, "GS_VENDOR_NVIDIA", VendorNVIDIA)
	assertCDefineUint(t, devText, "GS_DEFAULT_VFS", DefaultVFs)
	assertCDefineUint(t, devText, "GS_VFS_MAX", VFsMax)
	assertCDefineUint(t, devText, "GS_VFS_CEILING_HIDDEN", VFsCeilingHidden)
	assertCDefineUint(t, devText, "GS_MAX_PFS", MaxPFs)
	assertCDefineUint(t, devText, "GS_SLOT_FNS", SlotFns)
	assertCDefineUint(t, devText, "GS_ARI_FNS", ARIFns)
	assertCDefineUint(t, devText, "GS_MSIX_HIDE_BIT", MSIXHideBit)

	// 2. Verify gs_targets[] parity.
	targetRe := regexp.MustCompile(`\[(GS_\w+)\]\s*=\s*\{\s*(0x[0-9a-fA-F]+)\s*,\s*"([^"]+)"\s*,\s*(0x[0-9a-fA-F]+|0)\s*\}`)
	targetMatches := targetRe.FindAllStringSubmatch(devText, -1)
	if len(targetMatches) != 3 {
		t.Fatalf("expected 3 targets in gs_devices.h, parsed %d", len(targetMatches))
	}
	for _, m := range targetMatches {
		gen := parseCGen(t, m[1])
		wantDev := parseCUint16(t, m[2])
		wantName := m[3]
		wantSub := parseCUint16(t, m[4])
		got := gen.Target()
		if got.Device != wantDev || got.Name != wantName || got.Subsystem != wantSub {
			t.Errorf("target[%s] = %+v, want {0x%04x %q 0x%04x}", gen, got, wantDev, wantName, wantSub)
		}
	}

	// 3. Verify gs_id_ranges[] parity.
	rangeBlockRe := regexp.MustCompile(`(?s)gs_id_ranges\[\]\s*=\s*\{(.*?)\};`)
	rangeBlock := rangeBlockRe.FindStringSubmatch(devText)
	if rangeBlock == nil {
		t.Fatalf("gs_id_ranges[] not found in gs_devices.h")
	}
	rangeItemRe := regexp.MustCompile(`\{\s*(0x[0-9a-fA-F]+)\s*,\s*(0x[0-9a-fA-F]+)\s*,\s*(GS_\w+)\s*\}`)
	rangeMatches := rangeItemRe.FindAllStringSubmatch(rangeBlock[1], -1)
	if len(rangeMatches) != len(IDRanges) {
		t.Fatalf("IDRanges len = %d, C header has %d", len(IDRanges), len(rangeMatches))
	}
	for i, m := range rangeMatches {
		wantFirst := parseCUint16(t, m[1])
		wantLast := parseCUint16(t, m[2])
		wantGen := parseCGen(t, m[3])
		got := IDRanges[i]
		if got.First != wantFirst || got.Last != wantLast || got.Generation != wantGen {
			t.Errorf("IDRanges[%d] = %+v, want {0x%04x 0x%04x %s}", i, got, wantFirst, wantLast, wantGen)
		}
	}

	// 4. Verify every single entry in gs_devices[] parity (order, ID, offsets, tvfs, gen, laptop, die, name).
	devBlockRe := regexp.MustCompile(`(?s)static const struct gs_device gs_devices\[\]\s*=\s*\{(.*?)\};`)
	devBlock := devBlockRe.FindStringSubmatch(devText)
	if devBlock == nil {
		t.Fatalf("gs_devices[] not found in gs_devices.h")
	}
	entryRe := regexp.MustCompile(`GS_(AMPERE|ADA|BLACKWELL)(_LAPTOP)?_ENTRY\(\s*(0x[0-9a-fA-F]+)\s*,\s*"([^"]+)"\s*,\s*"([^"]+)"(?:\s*,\s*(\d+)u?)?\s*\)`)
	cEntries := entryRe.FindAllStringSubmatch(devBlock[1], -1)
	goEntries := All()
	if len(cEntries) != len(goEntries) {
		t.Fatalf("device count mismatch: Go has %d, C header has %d", len(goEntries), len(cEntries))
	}
	if len(goEntries) < 200 {
		t.Fatalf("suspiciously small device table: %d entries", len(goEntries))
	}

	seen := make(map[uint16]bool, len(goEntries))
	for i, m := range cEntries {
		gen := parseCGen(t, "GS_"+m[1])
		laptop := m[2] == "_LAPTOP"
		id := parseCUint16(t, m[3])
		die := m[4]
		name := m[5]
		var want Device
		switch gen {
		case GenAmpere:
			want = hiddenRow(id, GenAmpere, die, name, 16, laptop, true)
		case GenAda:
			tvfs, err := strconv.ParseUint(m[6], 10, 16)
			if err != nil {
				t.Fatalf("entry %d (0x%04x): bad Ada tvfs %q: %v", i, id, m[6], err)
			}
			want = hiddenRow(id, GenAda, die, name, uint16(tvfs), laptop, true)
		case GenBlackwell:
			want = Device{ID: id, TotalVFs: 1, Generation: GenBlackwell, Laptop: laptop, Listed: true, Die: die, Name: name}
		}

		got := goEntries[i]
		if got != want {
			t.Errorf("device[%d] (0x%04x) mismatch:\n  got:  %+v\n  want: %+v", i, id, got, want)
		}
		if seen[id] {
			t.Errorf("duplicate device ID 0x%04x in table", id)
		}
		seen[id] = true
		looked, ok := Lookup(id)
		if !ok || looked != want {
			t.Errorf("Lookup(0x%04x) = %+v, %v; want %+v", id, looked, ok, want)
		}
	}

	// 4b. Verify gs_generation_rows[] TotalVFs parity with Go Infer().
	genRowBlockRe := regexp.MustCompile(`(?s)gs_generation_rows\[\]\s*=\s*\{(.*?)\};`)
	genRowBlock := genRowBlockRe.FindStringSubmatch(devText)
	if genRowBlock == nil {
		t.Fatalf("gs_generation_rows[] not found in gs_devices.h")
	}
	if !strings.Contains(genRowBlock[1], `[GS_AMPERE] = GS_HIDDEN_ROW(0, GS_AMPERE, "unlisted", "NVIDIA GPU", 16u, 0)`) {
		t.Errorf("gs_generation_rows[GS_AMPERE] missing 16u TotalVFs parity with Infer()")
	}
	if !strings.Contains(genRowBlock[1], `[GS_ADA] = GS_HIDDEN_ROW(0, GS_ADA, "unlisted", "NVIDIA GPU", 1u, 0)`) {
		t.Errorf("gs_generation_rows[GS_ADA] missing 1u TotalVFs parity with Infer()")
	}
	bwMacroRe := regexp.MustCompile(`#define\s+GS_BLACKWELL_ROW\(.*?\)\s*\\\s*\n\s*\{\s*\(dev\),\s*0u,\s*0u,\s*0u,\s*0u,\s*(\d+)u,\s*GS_BLACKWELL`)
	bwMacroMatch := bwMacroRe.FindStringSubmatch(devText)
	if bwMacroMatch == nil || bwMacroMatch[1] != "1" {
		t.Errorf("GS_BLACKWELL_ROW total_vfs must be 1u for C/Go parity, got %v", bwMacroMatch)
	}

	// 5. Verify gs_majors.h parity.
	assertCDefineList(t, majText, "GS_ADMITTED_MAJORS", AdmittedMajors)
	assertCDefineList(t, majText, "GS_GR_CAPS_MAJORS", GrCapsMajors)
	assertCDefineUint(t, majText, "GS_WINDOWS_MAJOR_SPAN", WindowsMajorSpan)
}

func assertCDefineStr(t *testing.T, text, name, want string) {
	t.Helper()
	re := regexp.MustCompile(`#define\s+` + name + `\s+"([^"]+)"`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("#define %s not found", name)
	}
	if m[1] != want {
		t.Errorf("%s = %q in C, %q in Go", name, m[1], want)
	}
}

func assertCDefineUint(t *testing.T, text, name string, want uint64) {
	t.Helper()
	re := regexp.MustCompile(`#define\s+` + name + `\s+(0x[0-9a-fA-F]+|\d+)u?`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("#define %s not found", name)
	}
	v, err := strconv.ParseUint(m[1], 0, 64)
	if err != nil {
		t.Fatalf("parse %s=%q: %v", name, m[1], err)
	}
	if v != want {
		t.Errorf("%s = %d in C, %d in Go", name, v, want)
	}
}

func assertCDefineList(t *testing.T, text, name string, want []int) {
	t.Helper()
	re := regexp.MustCompile(`(?m)^#define\s+` + name + `\s+([0-9,\s]+)$`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("#define %s not found", name)
	}
	parts := strings.Split(strings.TrimSpace(m[1]), ",")
	if len(parts) != len(want) {
		t.Fatalf("%s has %d items in C, %d in Go", name, len(parts), len(want))
	}
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			t.Fatalf("parse %s[%d]=%q: %v", name, i, p, err)
		}
		if v != want[i] {
			t.Errorf("%s[%d] = %d in C, %d in Go", name, i, v, want[i])
		}
	}
}

func parseCGen(t *testing.T, s string) Generation {
	t.Helper()
	switch s {
	case "GS_AMPERE":
		return GenAmpere
	case "GS_ADA":
		return GenAda
	case "GS_BLACKWELL":
		return GenBlackwell
	default:
		t.Fatalf("unknown C generation %q", s)
		return 0
	}
}

func parseCUint16(t *testing.T, s string) uint16 {
	t.Helper()
	v, err := strconv.ParseUint(s, 0, 16)
	if err != nil {
		t.Fatalf("parse uint16 %q: %v", s, err)
	}
	return uint16(v)
}

func TestD193InferenceAndMajors(t *testing.T) {
	// Listed Ada RTX 4090.
	d := Entry(0x2684)
	if !d.Listed || d.Generation != GenAda || d.TotalVFs != 1 {
		t.Fatalf("Entry(0x2684) = %+v", d)
	}

	// Unlisted inside Blackwell range.
	bw := Entry(0x2d99)
	if bw.Listed || bw.Generation != GenBlackwell || !InRange(0x2d99) || bw.ID != 0x2d99 {
		t.Fatalf("Entry(0x2d99) = %+v", bw)
	}
	if w := UnlistedWarning(0x2d99); !strings.Contains(w, "10de:2d99") || !strings.Contains(w, "Blackwell") || strings.Contains(w, "outside") {
		t.Fatalf("unexpected in-range warning: %q", w)
	}

	// Unlisted gap between Ada (0x28ff) and Blackwell (0x2b00) -> nearest above (Blackwell).
	gap := Entry(0x2950)
	if gap.Listed || gap.Generation != GenBlackwell || InRange(0x2950) {
		t.Fatalf("Entry(0x2950) = %+v", gap)
	}
	if w := UnlistedWarning(0x2950); !strings.Contains(w, "outside every known generation range") {
		t.Fatalf("expected outside-range tail in warning, got %q", w)
	}

	// Unlisted above all ranges -> newest (Blackwell).
	future := Entry(0x3100)
	if future.Listed || future.Generation != GenBlackwell || InRange(0x3100) {
		t.Fatalf("Entry(0x3100) = %+v", future)
	}

	// Majors & gr-caps checks.
	if !IsAdmittedVersion("580.159.01") || !IsAdmittedVersion("620.70.04") || IsAdmittedVersion("550.90.07") {
		t.Fatalf("IsAdmittedVersion failed")
	}
	if !NeedsGrCaps("580.159.01") || !NeedsGrCaps("620.70.04") || NeedsGrCaps("550.90.07") {
		t.Fatalf("NeedsGrCaps failed")
	}
	if WindowsHostMajor("582.53") != 580 || WindowsHostMajor("621.14") != 620 || WindowsHostMajor("539.19") != 0 {
		t.Fatalf("WindowsHostMajor failed")
	}
}

func TestBDFAndGeometry(t *testing.T) {
	b, err := ParseBDF("0000:03:00.0")
	if err != nil || b.String() != "0000:03:00.0" || b.BusString() != "0000:03" || b.EnvSuffix() != "0000_03_00_0" || b.DevFn() != 0 {
		t.Fatalf("ParseBDF canonical: %+v, %v", b, err)
	}
	// Short form + uppercase hex.
	bShort, err := ParsePF("0A:00.0")
	if err != nil || bShort.String() != "0000:0a:00.0" {
		t.Fatalf("ParsePF short uppercase: %+v, %v", bShort, err)
	}
	// Extended VMD domain (>4 hex digits).
	bVMD, err := ParsePF("10000:01:00.0")
	if err != nil || bVMD.String() != "10000:01:00.0" {
		t.Fatalf("ParsePF VMD: %+v, %v", bVMD, err)
	}
	if _, err := ParsePF("0000:03:00.4"); err == nil {
		t.Fatalf("ParsePF should reject non-zero func")
	}
	if _, err := ParseStrictBDF("03:00.0"); err == nil {
		t.Fatalf("ParseStrictBDF should reject short form")
	}
	if _, err := ParseStrictBDF("0000:0A:00.0"); err == nil {
		t.Fatalf("ParseStrictBDF should reject uppercase")
	}

	var mask FnMask
	mask.Set(0)
	mask.Set(1)
	mask.Set(8)
	mask.Set(9)
	if got := mask.Text(16); got != "0-1, 8-9" {
		t.Fatalf("FnMask.Text = %q, want %q", got, "0-1, 8-9")
	}
	// Ada/Ampere slot geometry: offset 4, stride 1, occupied {0, 1} -> 4 VFs ok, 5 beyond slot.
	if g := CheckVFGeometry(4, 4, 1, mask, SlotFns); g != GeomOK {
		t.Fatalf("CheckVFGeometry 4 = %v", g)
	}
	if g := CheckVFGeometry(5, 4, 1, mask, SlotFns); g != GeomBeyondSlot {
		t.Fatalf("CheckVFGeometry 5 = %v", g)
	}
	// Collision at fn 8 on ARI bus.
	if g := CheckVFGeometry(7, 2, 1, mask, ARIFns); g != GeomCollision {
		t.Fatalf("CheckVFGeometry collision = %v", g)
	}
	if n := MaxGeometryVFs(2, 1, mask, ARIFns, VFsMax); n != 6 {
		t.Fatalf("MaxGeometryVFs = %d, want 6 (fns 2..7 before collision at 8)", n)
	}
}

func TestD194PlanMechsAndB2Fix(t *testing.T) {
	adaGeForce := Entry(0x2783) // RTX 4070 SUPER
	adaTarget := Entry(0x26b1)  // RTX 6000 Ada
	bwGeForce := Entry(0x2d04)  // RTX 5060 Ti
	bwTarget := Entry(0x2bb5)   // RTX PRO 6000 BSE

	// 1. Ada GeForce with hidden caps -> livepatch + identity, no vfcount.
	p := PlanMechs(CardCaps{Device: adaGeForce, ChainTotalVFs: 0, SRIOVOffset: 4, SRIOVStride: 1}, 4, 0)
	if !p.UseLivepatch || !p.UseIdentity || p.UseVFCount || p.LivepatchVFs != 4 || p.MaxVFs != 4 {
		t.Fatalf("Ada GeForce plan = %+v", p)
	}

	// 2. RTX 6000 Ada with standard-chain SR-IOV already exposed -> all mechanisms skipped by default.
	p = PlanMechs(CardCaps{Device: adaTarget, ChainTotalVFs: 16}, 4, 0)
	if p.UseLivepatch || p.UseIdentity || p.UseVFCount || p.LivepatchVFs != 0 {
		t.Fatalf("RTX 6000 Ada default plan = %+v", p)
	}

	// 3. Blackwell GeForce (hw_totalvfs=1, ARI=true, want=8) -> identity + vfcount=8, no livepatch.
	p = PlanMechs(CardCaps{
		Device:        bwGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		SRIOVOffset:   2,
		SRIOVStride:   1,
	}, 8, 0)
	if p.UseLivepatch || !p.UseIdentity || !p.UseVFCount || p.LivepatchVFs != 8 || p.MaxVFs != 32 {
		t.Fatalf("Blackwell 8-VF plan = %+v", p)
	}

	// 4. D191: Blackwell up to 32 VFs.
	p = PlanMechs(CardCaps{
		Device:        bwTarget,
		ChainTotalVFs: 1,
		ARICapable:    true,
		SRIOVOffset:   2,
		SRIOVStride:   1,
	}, 32, 0)
	if p.UseLivepatch || p.UseIdentity || !p.UseVFCount || p.LivepatchVFs != 32 || p.MaxVFs != 32 {
		t.Fatalf("Blackwell 32-VF plan = %+v", p)
	}

	// 5. CRITICAL B2 FIX #1: force.<addr>=vfcount with want=1 (must allow LivepatchVFs=1, NOT reject <2!).
	p = PlanMechs(CardCaps{
		Device:        bwGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		SRIOVOffset:   2,
		SRIOVStride:   1,
	}, 1, MechVFCount)
	if !p.UseVFCount || p.LivepatchVFs != 1 {
		t.Fatalf("B2 fix #1 failed (want=1 + force=vfcount): %+v", p)
	}

	// 6. CRITICAL B2 FIX #2: force.<addr>=vfcount when ceiling <= hw_totalvfs < want.
	// Without ARI, offset=2 stride=1 -> geometry ceiling is 6 (fns 2..7).
	// hw_totalvfs=8, want=16 -> ceiling(6) <= hw_totalvfs(8) < want(16).
	p = PlanMechs(CardCaps{
		Device:        bwGeForce,
		ChainTotalVFs: 8,
		ARICapable:    false,
		SRIOVOffset:   2,
		SRIOVStride:   1,
	}, 16, MechVFCount)
	if !p.UseVFCount || p.LivepatchVFs != 6 || p.MaxVFs != 6 {
		t.Fatalf("B2 fix #2 failed (ceiling <= hw_totalvfs < want + force=vfcount): %+v", p)
	}

	// Without force in the same case, hw_totalvfs(8) already satisfies ceiling(6), so vfcount is skipped.
	pNoForce := PlanMechs(CardCaps{
		Device:        bwGeForce,
		ChainTotalVFs: 8,
		ARICapable:    false,
		SRIOVOffset:   2,
		SRIOVStride:   1,
	}, 16, 0)
	if pNoForce.UseVFCount || pNoForce.LivepatchVFs != 0 || pNoForce.MaxVFs != 6 {
		t.Fatalf("expected vfcount skipped without force: %+v", pNoForce)
	}

	// 7. ParseMechs round-trip & validation.
	m, err := ParseMechs("vfcount,livepatch,identity")
	if err != nil || m != (MechLivepatch|MechIdentity|MechVFCount) || m.String() != "livepatch,identity,vfcount" {
		t.Fatalf("ParseMechs = %v, %v, %q", m, err, m.String())
	}
	for _, bad := range []string{"", "foo", "identity,identity", "identity,", ",identity"} {
		if _, err := ParseMechs(bad); err == nil {
			t.Errorf("ParseMechs(%q) should fail", bad)
		}
	}
}

func TestARIActivePlanMechs(t *testing.T) {
	ampGeForce := Entry(0x2204) // RTX 3090 (TotalVFs=16)
	adaGeForce := Entry(0x2783) // RTX 4070 SUPER (TotalVFs=1)

	// 1. Ampere ARI active: want <= 16 -> ZERO kernel hooks (UseLivepatch=false, UseVFCount=false).
	for _, want := range []int{1, 4, 8, 16} {
		p := PlanMechs(CardCaps{
			Device:        ampGeForce,
			ChainTotalVFs: 16,
			ARICapable:    true,
			ARIActive:     true,
			SRIOVOffset:   4,
			SRIOVStride:   1,
		}, want, 0)
		if p.UseLivepatch || p.UseVFCount || p.LivepatchVFs != 0 || p.MaxVFs != VFsMax || !p.UseIdentity {
			t.Fatalf("Ampere ARI active want=%d: got %+v, want 0-hook MaxVFs=32", want, p)
		}
	}

	// 2. Ampere ARI active: want = 24 (> native 16) -> UseLivepatch=false, UseVFCount=true, LivepatchVFs=24.
	pAmp24 := PlanMechs(CardCaps{
		Device:        ampGeForce,
		ChainTotalVFs: 16,
		ARICapable:    true,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 24, 0)
	if pAmp24.UseLivepatch || !pAmp24.UseVFCount || pAmp24.LivepatchVFs != 24 || pAmp24.MaxVFs != VFsMax {
		t.Fatalf("Ampere ARI active want=24: got %+v", pAmp24)
	}

	// 2b. Ampere ARI active with ChainTotalVFs=0 falls back to Device.TotalVFs (16).
	pAmpFallback16 := PlanMechs(CardCaps{
		Device:      ampGeForce,
		ARICapable:  true,
		ARIActive:   true,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}, 16, 0)
	if pAmpFallback16.UseLivepatch || pAmpFallback16.UseVFCount || pAmpFallback16.LivepatchVFs != 0 || pAmpFallback16.MaxVFs != VFsMax {
		t.Fatalf("Ampere ARI active (ChainTotalVFs=0) want=16: got %+v", pAmpFallback16)
	}
	pAmpFallback24 := PlanMechs(CardCaps{
		Device:      ampGeForce,
		ARICapable:  true,
		ARIActive:   true,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}, 24, 0)
	if pAmpFallback24.UseLivepatch || !pAmpFallback24.UseVFCount || pAmpFallback24.LivepatchVFs != 24 || pAmpFallback24.MaxVFs != VFsMax {
		t.Fatalf("Ampere ARI active (ChainTotalVFs=0) want=24: got %+v", pAmpFallback24)
	}

	// 3. Ada ARI active (HWTotalVFs=1): want=8 and want=32 -> UseLivepatch=false, UseVFCount=true.
	for _, want := range []int{8, 32} {
		p := PlanMechs(CardCaps{
			Device:        adaGeForce,
			ChainTotalVFs: 1,
			ARICapable:    true,
			ARIActive:     true,
			SRIOVOffset:   4,
			SRIOVStride:   1,
		}, want, 0)
		if p.UseLivepatch || !p.UseVFCount || p.LivepatchVFs != want || p.MaxVFs != VFsMax || !p.UseIdentity {
			t.Fatalf("Ada ARI active want=%d: got %+v", want, p)
		}
	}

	// 3b. Ada ARI active with want=1 (equals native HWTotalVFs=1): no vfcount unless forced.
	pAda1 := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 1, 0)
	if pAda1.UseLivepatch || pAda1.UseVFCount || pAda1.LivepatchVFs != 0 || pAda1.MaxVFs != VFsMax {
		t.Fatalf("Ada ARI active want=1: got %+v", pAda1)
	}
	pAda1Force := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 1, MechVFCount)
	if pAda1Force.UseLivepatch || !pAda1Force.UseVFCount || pAda1Force.LivepatchVFs != 1 {
		t.Fatalf("Ada ARI active want=1 + force=vfcount: got %+v", pAda1Force)
	}

	// 3c. Ada ARI active respects ARI bus geometry collisions (occupied fn 12 -> max 8 VFs at fns 4..11).
	var occ FnMask
	occ.Set(0)
	occ.Set(1)
	occ.Set(12)
	pAdaGeom := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
		OccupiedFns:   [4]uint64(occ),
	}, 16, 0)
	if pAdaGeom.UseLivepatch || !pAdaGeom.UseVFCount || pAdaGeom.MaxVFs != 8 || pAdaGeom.LivepatchVFs != 8 {
		t.Fatalf("Ada ARI active geometry clamp: got %+v, want MaxVFs=8 LivepatchVFs=8", pAdaGeom)
	}

	// 4. Explicit force=livepatch on ARI-enabled card falls back to legacy hidden-cap livepatch (MaxVFs=4).
	pForceLP := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    true,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 8, MechLivepatch)
	if !pForceLP.UseLivepatch || pForceLP.UseVFCount || pForceLP.MaxVFs != VFsCeilingHidden || pForceLP.LivepatchVFs != VFsCeilingHidden {
		t.Fatalf("force=livepatch fallback: got %+v, want UseLivepatch=true MaxVFs=4", pForceLP)
	}

	// 5. Legacy locked fallback (ARIActive=false): preserves exact VFsCeilingHidden=4 / SlotFns=8.
	for _, dev := range []Device{ampGeForce, adaGeForce} {
		pLocked := PlanMechs(CardCaps{
			Device:        dev,
			ChainTotalVFs: 0,
			ARIActive:     false,
			SRIOVOffset:   4,
			SRIOVStride:   1,
		}, 16, 0)
		if !pLocked.UseLivepatch || pLocked.UseVFCount || pLocked.MaxVFs != VFsCeilingHidden || pLocked.LivepatchVFs != VFsCeilingHidden {
			t.Fatalf("legacy locked %s: got %+v, want UseLivepatch=true MaxVFs=4", dev.Name, pLocked)
		}
	}

	// 6. P2-1 regression: ARIActive=true on a non-ARI-forwarding upstream port (ARICapable=false, e.g. pci=noari)
	// must stay within 3-bit SlotFns (8) and VFsCeilingHidden (4) so geforce_sriov.ko never rejects with -EINVAL.
	pAdaNoARI := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    false,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 8, 0)
	if pAdaNoARI.UseLivepatch || !pAdaNoARI.UseVFCount || pAdaNoARI.MaxVFs != VFsCeilingHidden || pAdaNoARI.LivepatchVFs != VFsCeilingHidden {
		t.Fatalf("Ada ARIActive without ARICapable: got %+v, want UseVFCount=true MaxVFs=4 LivepatchVFs=4", pAdaNoARI)
	}

	pAmpNoARI := PlanMechs(CardCaps{
		Device:        ampGeForce,
		ChainTotalVFs: 16,
		ARICapable:    false,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
	}, 8, 0)
	if pAmpNoARI.UseLivepatch || pAmpNoARI.UseVFCount || pAmpNoARI.MaxVFs != VFsCeilingHidden || pAmpNoARI.LivepatchVFs != 0 {
		t.Fatalf("Ampere ARIActive without ARICapable: got %+v, want zero-hook MaxVFs=4", pAmpNoARI)
	}

	var occSlot FnMask
	occSlot.Set(0)
	occSlot.Set(6)
	pAdaNoARICollision := PlanMechs(CardCaps{
		Device:        adaGeForce,
		ChainTotalVFs: 1,
		ARICapable:    false,
		ARIActive:     true,
		SRIOVOffset:   4,
		SRIOVStride:   1,
		OccupiedFns:   [4]uint64(occSlot),
	}, 8, 0)
	if pAdaNoARICollision.UseLivepatch || !pAdaNoARICollision.UseVFCount || pAdaNoARICollision.MaxVFs != 2 || pAdaNoARICollision.LivepatchVFs != 2 {
		t.Fatalf("Ada ARIActive without ARICapable + slot collision at fn 6: got %+v, want MaxVFs=2 LivepatchVFs=2", pAdaNoARICollision)
	}
}

// TestVersionParityAllFiles verifies that every versioned kernel packaging/source
// file (kernel/dkms.conf, kernel-plm/dkms.conf, kernel-plm/main.c) stays in sync
// with devices.Version.
func TestVersionParityAllFiles(t *testing.T) {
	checks := []struct {
		relPath string
		re      *regexp.Regexp
		label   string
	}{
		{
			relPath: filepath.Join("..", "..", "kernel", "dkms.conf"),
			re:      regexp.MustCompile(`(?m)^PACKAGE_VERSION="([^"]+)"$`),
			label:   "PACKAGE_VERSION",
		},
		{
			relPath: filepath.Join("..", "..", "kernel-plm", "dkms.conf"),
			re:      regexp.MustCompile(`(?m)^PACKAGE_VERSION="([^"]+)"$`),
			label:   "PACKAGE_VERSION",
		},
		{
			relPath: filepath.Join("..", "..", "kernel-plm", "main.c"),
			re:      regexp.MustCompile(`(?m)^MODULE_VERSION\("([^"]+)"\);$`),
			label:   "MODULE_VERSION",
		},
	}

	for _, tc := range checks {
		data, err := os.ReadFile(tc.relPath)
		if err != nil {
			t.Fatalf("read %s: %v", tc.relPath, err)
		}
		m := tc.re.FindStringSubmatch(string(data))
		if m == nil {
			t.Fatalf("%s: %s not found", tc.relPath, tc.label)
		}
		if m[1] != Version {
			t.Errorf("%s: %s = %q, want devices.Version %q", tc.relPath, tc.label, m[1], Version)
		}
	}
}

func TestNativeStandardSRIOV_AmpereAllowlist(t *testing.T) {
	nativeAmpere := []uint16{0x2230, 0x2231, 0x2233, 0x2235, 0x2236, 0x2238, 0x25b6}
	for _, id := range nativeAmpere {
		d := Entry(id)
		if !d.NativeStandardSRIOV() {
			t.Errorf("Ampere native Pro SKU 0x%04x (%s, die %s): NativeStandardSRIOV() = false, want true", id, d.Name, d.Die)
		}
	}

	hiddenAmpereGL := []uint16{0x2232, 0x223f, 0x24b1, 0x25b0, 0x25b2, 0x2206, 0x2204, 0x24b0, 0x24b6}
	for _, id := range hiddenAmpereGL {
		d := Entry(id)
		if d.NativeStandardSRIOV() {
			t.Errorf("Ampere hidden-cap SKU 0x%04x (%s, die %s): NativeStandardSRIOV() = true, want false", id, d.Name, d.Die)
		}
	}

	// Ada Pro native vs consumer/laptop, and Blackwell native.
	if !Entry(0x26b1).NativeStandardSRIOV() {
		t.Errorf("RTX 6000 Ada (0x26b1): NativeStandardSRIOV() = false, want true")
	}
	if Entry(0x2684).NativeStandardSRIOV() {
		t.Errorf("RTX 4090 (0x2684): NativeStandardSRIOV() = true, want false")
	}
	if !Entry(0x2d04).NativeStandardSRIOV() {
		t.Errorf("RTX 5060 Ti (0x2d04): NativeStandardSRIOV() = false, want true")
	}
}

func TestInferUnsupportedGenerationsAndRTXPro500072G(t *testing.T) {
	// Pre-Ampere (Kepler/Maxwell/Pascal/Turing/GA100 <= 0x21ff) and Hopper (0x2300..0x23ff)
	// must NEVER masquerade as GenAmpere with hidden SR-IOV offsets.
	unsupportedIDs := []uint16{
		0x128b, // GT 710 (Kepler)
		0x13c2, // GTX 970 (Maxwell)
		0x1b80, // GTX 1080 (Pascal)
		0x1c82, // GTX 1050 Ti (Pascal)
		0x1e04, // RTX 2080 Ti (Turing)
		0x1f08, // RTX 2060 (Turing)
		0x20b0, // A100 (GA100)
		0x2182, // GTX 1660 Ti (Turing)
		0x21ff, // upper pre-Ampere bound
		0x2300, // Hopper lower bound
		0x2330, // H100 (GH100)
		0x23ff, // Hopper upper bound
	}
	for _, id := range unsupportedIDs {
		d := Entry(id)
		if d.Generation != GenUnsupported {
			t.Errorf("Entry(0x%04x).Generation = %s, want unsupported", id, d.Generation)
		}
		if d.Generation.Supported() || IsSupported(id) || InRange(id) {
			t.Errorf("0x%04x must not be treated as supported", id)
		}
		if d.Generation.HiddenCaps() || d.SRIOVPos != 0 || d.TotalVFs != 0 || d.Generation.VFCeiling() != 0 {
			t.Errorf("0x%04x must have zero SR-IOV metadata: %+v", id, d)
		}
		if d.NativeStandardSRIOV() {
			t.Errorf("0x%04x NativeStandardSRIOV() = true, want false", id)
		}
		if w := UnlistedWarning(id); !strings.Contains(w, "not supported") {
			t.Errorf("UnlistedWarning(0x%04x) = %q, want 'not supported'", id, w)
		}
	}

	// Verify listed and in-range supported IDs still work as expected.
	if !IsSupported(0x2204) || !IsSupported(0x2783) || !IsSupported(0x2d04) || !IsSupported(0x2699) {
		t.Fatalf("expected Ampere/Ada/Blackwell IDs to be supported")
	}

	// Verify 0x2bb3 (RTX PRO 5000 Blackwell) 48 GiB vs 72 GiB SKU disambiguation.
	const gib = uint64(1) << 30
	if got := CatalogVRAMMiB(0x2bb3, 64*gib); got != 49152 {
		t.Fatalf("CatalogVRAMMiB(0x2bb3, 64G BAR1) = %d, want 49152", got)
	}
	if got := CatalogVRAMMiB(0x2bb3, 256<<20); got != 49152 {
		t.Fatalf("CatalogVRAMMiB(0x2bb3, 256M BAR1) = %d, want 49152", got)
	}
	if got := CatalogVRAMMiB(0x2bb3, 128*gib); got != 73728 {
		t.Fatalf("CatalogVRAMMiB(0x2bb3, 128G BAR1) = %d, want 73728", got)
	}
}
