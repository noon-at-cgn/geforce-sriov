// SPDX-License-Identifier: MIT

package devices

import "testing"

func TestAudit064_P1_2_UnlistedInferTotalVFsAndColdBootARI(t *testing.T) {
	adaUnlisted := Entry(0x2699)
	if adaUnlisted.Listed || adaUnlisted.Generation != GenAda || adaUnlisted.TotalVFs != 1 {
		t.Fatalf("unlisted Ada Entry(0x2699) = %+v, want Listed=false GenAda TotalVFs=1", adaUnlisted)
	}
	ampUnlisted := Entry(0x2299)
	if ampUnlisted.Listed || ampUnlisted.Generation != GenAmpere || ampUnlisted.TotalVFs != 16 {
		t.Fatalf("unlisted Ampere Entry(0x2299) = %+v, want Listed=false GenAmpere TotalVFs=16", ampUnlisted)
	}
	bwUnlisted := Entry(0x2d99)
	if bwUnlisted.Listed || bwUnlisted.Generation != GenBlackwell || bwUnlisted.TotalVFs != 1 {
		t.Fatalf("unlisted Blackwell Entry(0x2d99) = %+v, want Listed=false GenBlackwell TotalVFs=1", bwUnlisted)
	}

	// Cold boot with ARI active before Arm B rescan (ChainTotalVFs=0, LiveTotalVFs=0):
	// unlisted Ada wanting 4 VFs MUST plan UseVFCount=true so vfcount_bdfs= is passed.
	pAda := PlanMechs(CardCaps{
		Device:      adaUnlisted,
		ARICapable:  true,
		ARIActive:   true,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}, 4, 0)
	if pAda.UseLivepatch || !pAda.UseVFCount || pAda.LivepatchVFs != 4 {
		t.Fatalf("unlisted Ada cold-boot ARI plan = %+v, want UseVFCount=true LivepatchVFs=4", pAda)
	}

	// Unlisted Ampere with native TotalVFs=16 skips vfcount for <=16 VFs and enables it for 24 VFs.
	pAmp16 := PlanMechs(CardCaps{
		Device:      ampUnlisted,
		ARICapable:  true,
		ARIActive:   true,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}, 16, 0)
	if pAmp16.UseLivepatch || pAmp16.UseVFCount {
		t.Fatalf("unlisted Ampere cold-boot ARI want=16 plan = %+v, want zero-hook", pAmp16)
	}
	pAmp24 := PlanMechs(CardCaps{
		Device:      ampUnlisted,
		ARICapable:  true,
		ARIActive:   true,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}, 24, 0)
	if pAmp24.UseLivepatch || !pAmp24.UseVFCount || pAmp24.LivepatchVFs != 24 {
		t.Fatalf("unlisted Ampere cold-boot ARI want=24 plan = %+v, want UseVFCount=true LivepatchVFs=24", pAmp24)
	}

	// Unlisted Blackwell cold-boot (ChainTotalVFs=0, LiveTotalVFs=0) wanting 4 VFs plans UseVFCount=true.
	pBW := PlanMechs(CardCaps{
		Device:      bwUnlisted,
		ARICapable:  true,
		SRIOVOffset: 2,
		SRIOVStride: 1,
	}, 4, 0)
	if pBW.UseLivepatch || !pBW.UseVFCount || pBW.LivepatchVFs != 4 {
		t.Fatalf("unlisted Blackwell cold-boot plan = %+v, want UseVFCount=true LivepatchVFs=4", pBW)
	}
}

func TestAudit064_P0_1_CatalogVRAMMiB(t *testing.T) {
	const gib = uint64(1) << 30
	if got := CatalogVRAMMiB(0x2d04, 16*gib); got != 16384 {
		t.Fatalf("RTX 5060 Ti 16G BAR1 CatalogVRAMMiB = %d, want 16384", got)
	}
	if got := CatalogVRAMMiB(0x2d04, 8*gib); got != 8192 {
		t.Fatalf("RTX 5060 Ti 8G BAR1 CatalogVRAMMiB = %d, want 8192", got)
	}
	if got := CatalogVRAMMiB(0x2783, 16*gib); got != 12288 {
		t.Fatalf("RTX 4070 SUPER CatalogVRAMMiB = %d, want 12288", got)
	}
	if got := CatalogVRAMMiB(0x2484, 8*gib); got != 8192 {
		t.Fatalf("RTX 3070 CatalogVRAMMiB = %d, want 8192", got)
	}
	if got := CatalogVRAMMiB(0x2b85, 32*gib); got != 32768 {
		t.Fatalf("RTX 5090 CatalogVRAMMiB = %d, want 32768", got)
	}
	if got := CatalogVRAMMiB(0x2999, 16*gib); got != 0 {
		t.Fatalf("unlisted ID CatalogVRAMMiB = %d, want 0", got)
	}
	// Dual-SKU 0x2504 (RTX 3060 8G/12G): 8 GiB BAR1 -> 8192, 16 GiB BAR1 -> 12288, ReBAR-off -> 0.
	if got := CatalogVRAMMiB(0x2504, 8*gib); got != 8192 {
		t.Fatalf("RTX 3060 8G (0x2504) 8G BAR1 = %d, want 8192", got)
	}
	if got := CatalogVRAMMiB(0x2504, 16*gib); got != 12288 {
		t.Fatalf("RTX 3060 12G (0x2504) 16G BAR1 = %d, want 12288", got)
	}
	if got := CatalogVRAMMiB(0x2504, 256<<20); got != 0 {
		t.Fatalf("RTX 3060 (0x2504) ReBAR-off = %d, want 0", got)
	}
	// Dual-SKU 0x2d04 (RTX 5060 Ti 8G/16G): ReBAR-off -> 0 (never misreport 16G on 8G card).
	if got := CatalogVRAMMiB(0x2d04, 256<<20); got != 0 {
		t.Fatalf("RTX 5060 Ti (0x2d04) ReBAR-off = %d, want 0", got)
	}
	// 0x2803 / 0x2788 (RTX 4060 Ti 8G): ReBAR-off -> 8192, not 16384.
	for _, id := range []uint16{0x2803, 0x2788} {
		if got := CatalogVRAMMiB(id, 256<<20); got != 8192 {
			t.Fatalf("RTX 4060 Ti (0x%04x) ReBAR-off = %d, want 8192", id, got)
		}
		if got := CatalogVRAMMiB(id, 16*gib); got != 16384 {
			t.Fatalf("RTX 4060 Ti (0x%04x) 16G BAR1 = %d, want 16384", id, got)
		}
	}
	// Hopper GH100 (0x2300..0x23ff) must NOT be inside Ampere IDRanges.
	for _, hopperID := range []uint16{0x2329, 0x2330, 0x2331, 0x2335} {
		if InRange(hopperID) {
			t.Fatalf("Hopper 0x%04x must not be InRange (excluded from Ampere)", hopperID)
		}
	}
	// Listed Blackwell cold-boot (ChainTotalVFs=0, LiveTotalVFs=0) must plan UseVFCount=true just like unlisted Blackwell.
	for _, id := range []uint16{0x2b85, 0x2d04} {
		bw := Entry(id)
		if bw.TotalVFs != 1 {
			t.Fatalf("listed Blackwell 0x%04x TotalVFs = %d, want 1", id, bw.TotalVFs)
		}
		p := PlanMechs(CardCaps{
			Device:      bw,
			ARICapable:  true,
			SRIOVOffset: 2,
			SRIOVStride: 1,
		}, 4, 0)
		if p.UseLivepatch || !p.UseVFCount || p.LivepatchVFs != 4 {
			t.Fatalf("listed Blackwell 0x%04x cold-boot plan = %+v, want UseVFCount=true LivepatchVFs=4", id, p)
		}
	}
	// Verify the 14 added retail desktop/workstation/datacenter SKUs have non-zero CatalogVRAMMiB.
	for _, id := range []uint16{
		0x2681, 0x26b7, 0x27b6, 0x27b7,
		0x220d, 0x2487, 0x248a, 0x2501, 0x2507, 0x2508, 0x2531, 0x2544, 0x25b0, 0x25b2, 0x25b6,
	} {
		if got := CatalogVRAMMiB(id, 16*gib); got == 0 {
			t.Fatalf("retail SKU 0x%04x CatalogVRAMMiB(16G BAR1) = 0, want > 0", id)
		}
	}
}
