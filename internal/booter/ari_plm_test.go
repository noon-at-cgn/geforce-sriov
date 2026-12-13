package booter

import (
	"reflect"
	"testing"
)

func TestARIPLMSlots_DefaultUnchangedAndWithTensor4Slot(t *testing.T) {
	want3 := []PLMSlot{
		{Offset: 0x001FA7CC, Value: 0xfffff0ff, Name: "WPR_CFG_PLM"},
		{Offset: 0x00088FEC, Value: 0xffffffff, Name: "XVE_PLM_SRIOV_ARI"},
		{Offset: 0x00088FE8, Value: 0xffffffff, Name: "XVE_PLM_VF_BAR1"},
	}
	got3 := ARIPLMSlots()
	if !reflect.DeepEqual(got3, want3) {
		t.Fatalf("ARIPLMSlots() = %+v, want %+v", got3, want3)
	}

	// Mutating the returned slice must not affect subsequent calls.
	got3[0].Offset = 0xdeadbeef
	if fresh := ARIPLMSlots(); !reflect.DeepEqual(fresh, want3) {
		t.Fatalf("ARIPLMSlots() mutated across calls: got %+v, want %+v", fresh, want3)
	}

	want4 := append(append([]PLMSlot(nil), want3...), PLMSlot{
		Offset: 0x00823804,
		Value:  0xffffffff,
		Name:   "FEAT_OVR_PLM",
	})
	got4 := ARIPLMSlotsWithTensor()
	if !reflect.DeepEqual(got4, want4) {
		t.Fatalf("ARIPLMSlotsWithTensor() = %+v, want %+v", got4, want4)
	}
	if len(ARIPLMSlots()) != 3 {
		t.Fatalf("ARIPLMSlots() length changed to %d, want 3", len(ARIPLMSlots()))
	}
}

func TestPLMSlotsForConfig(t *testing.T) {
	gotOn := PLMSlotsForConfig(true)
	if !reflect.DeepEqual(gotOn, ARIPLMSlotsWithTensor()) || len(gotOn) != 4 {
		t.Fatalf("PLMSlotsForConfig(true) = %+v, want 4-slot ARIPLMSlotsWithTensor()", gotOn)
	}
	gotOff := PLMSlotsForConfig(false)
	if !reflect.DeepEqual(gotOff, ARIPLMSlots()) || len(gotOff) != 3 {
		t.Fatalf("PLMSlotsForConfig(false) = %+v, want 3-slot ARIPLMSlots()", gotOff)
	}
	// Mutating returned slices must not affect subsequent calls.
	gotOn[3].Offset = 0xdeadbeef
	gotOff[0].Offset = 0xdeadbeef
	if freshOn := PLMSlotsForConfig(true); freshOn[3].Offset != PLMFeatOvr {
		t.Fatalf("PLMSlotsForConfig(true) mutated across calls: %+v", freshOn)
	}
	if freshOff := PLMSlotsForConfig(false); freshOff[0].Offset != RegWPRCfgPLM {
		t.Fatalf("PLMSlotsForConfig(false) mutated across calls: %+v", freshOff)
	}
}

func TestTensorFP32AndPRIFaultHelpers(t *testing.T) {
	// Verify exact hardware register constants.
	if RegPMCBoot42 != 0x00000a00 ||
		PLMFeatOvr != 0x00823804 ||
		RegFeatReadout1 != 0x00823818 ||
		RegSpeedSelect0 != 0x0082381c ||
		ValSpeedSelect0Full != 0x88888888 ||
		RegSpeedSelect1 != 0x00823820 ||
		ValSpeedSelect1Full != 0x00000008 ||
		TensorFP32Mask != 0x07ffffff {
		t.Fatalf("unexpected register constant(s)")
	}

	priCases := []struct {
		val  uint32
		want bool
	}{
		{0xbad00000, true},
		{0xbadf1500, true},
		{0xbadf5040, true},
		{0xbadfffff, true},
		{0xbacfffff, false},
		{0xbae00000, false},
		{0x00000000, false},
		{0x194000a1, false},
		{0xffffffcf, false},
		{0xffffffff, false}, // valid open PLM, NOT a PRI fault
	}
	for _, tc := range priCases {
		if got := IsPRIFault(tc.val); got != tc.want {
			t.Errorf("IsPRIFault(0x%08x) = %v, want %v", tc.val, got, tc.want)
		}
	}

	tensorCases := []struct {
		name    string
		readout uint32
		want    bool
	}{
		{name: "full_rate_zero", readout: 0x00000000, want: true},
		{name: "full_rate_upper_bits_ignored", readout: 0xf8000000, want: true},
		{name: "throttled_low_bit", readout: 0x00000001, want: false},
		{name: "throttled_high_masked_bit", readout: 0x04000000, want: false},
		{name: "throttled_typical_half_rate", readout: 0x01111111, want: false},
		{name: "pri_fault_base", readout: 0xbad00000, want: false},
		{name: "pri_fault_detail", readout: 0xbadf5040, want: false},
		{name: "bus_loss_all_ones", readout: 0xffffffff, want: false},
	}
	for _, tc := range tensorCases {
		if got := TensorFP32FullRate(tc.readout); got != tc.want {
			t.Errorf("%s: TensorFP32FullRate(0x%08x) = %v, want %v", tc.name, tc.readout, got, tc.want)
		}
	}
}
