package driver

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// realisticStockVGPUConfigXML mirrors NVIDIA R580/R620 vgpuConfig.xml structure
// for Ampere (0x2230 + 0x2238 A10M anchors 804/805), Ada (0x26B1 + 0x26B2
// RTX5000-Ada anchor 1035, including 941 1Q with 1024+0+32=1056 MiB), and
// Blackwell (0x2BB5/0x204E 3Q..96Q), complete with <devId> and <digest>.
const realisticStockVGPUConfigXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <version>1.0</version>
  <vgpuType id="524" name="NVIDIA RTXA6000-1Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x14FC"/>
    <profileSize>0x40000000</profileSize><framebuffer>0x38000000</framebuffer><fbReservation>0x8000000</fbReservation>
  </vgpuType>
  <vgpuType id="525" name="NVIDIA RTXA6000-2Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x14FD"/>
    <profileSize>0x80000000</profileSize><framebuffer>0x74000000</framebuffer><fbReservation>0xc000000</fbReservation>
  </vgpuType>
  <vgpuType id="526" name="NVIDIA RTXA6000-3Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x14FE"/>
    <profileSize>0xc0000000</profileSize><framebuffer>0xb0000000</framebuffer><fbReservation>0x10000000</fbReservation>
  </vgpuType>
  <vgpuType id="527" name="NVIDIA RTXA6000-4Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x14FF"/>
    <profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation>
  </vgpuType>
  <vgpuType id="528" name="NVIDIA RTXA6000-6Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1500"/>
    <profileSize>0x180000000</profileSize><framebuffer>0x164000000</framebuffer><fbReservation>0x1c000000</fbReservation>
  </vgpuType>
  <vgpuType id="529" name="NVIDIA RTXA6000-8Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1501"/>
    <profileSize>0x200000000</profileSize><framebuffer>0x1dc000000</framebuffer><fbReservation>0x24000000</fbReservation>
  </vgpuType>
  <vgpuType id="530" name="NVIDIA RTXA6000-12Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1502"/>
    <profileSize>0x300000000</profileSize><framebuffer>0x2cc000000</framebuffer><fbReservation>0x34000000</fbReservation>
  </vgpuType>
  <vgpuType id="531" name="NVIDIA RTXA6000-16Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1503"/>
    <profileSize>0x400000000</profileSize><framebuffer>0x3bc000000</framebuffer><fbReservation>0x44000000</fbReservation>
  </vgpuType>
  <vgpuType id="532" name="NVIDIA RTXA6000-24Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1504"/>
    <profileSize>0x600000000</profileSize><framebuffer>0x59c000000</framebuffer><fbReservation>0x64000000</fbReservation>
  </vgpuType>
  <vgpuType id="533" name="NVIDIA RTXA6000-48Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1505"/>
    <profileSize>0xc00000000</profileSize><framebuffer>0xb3c000000</framebuffer><fbReservation>0xc4000000</fbReservation>
  </vgpuType>
  <vgpuType id="804" name="NVIDIA A10M-10Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2238" subsystemVendorId="0x10de" subsystemId="0x16A9"/>
    <profileSize>0x280000000</profileSize><framebuffer>0x254000000</framebuffer><fbReservation>0x2C000000</fbReservation>
  </vgpuType>
  <vgpuType id="805" name="NVIDIA A10M-20Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2238" subsystemVendorId="0x10de" subsystemId="0x16AA"/>
    <profileSize>0x500000000</profileSize><framebuffer>0x4AC000000</framebuffer><fbReservation>0x54000000</fbReservation>
  </vgpuType>

  <vgpuType id="941" name="NVIDIA RTX6000-Ada-1Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170A"/>
    <profileSize>0x40000000</profileSize><framebuffer>0x40000000</framebuffer><fbReservation>0x0</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="942" name="NVIDIA RTX6000-Ada-2Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170B"/>
    <profileSize>0x80000000</profileSize><framebuffer>0x78000000</framebuffer><fbReservation>0x6000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="943" name="NVIDIA RTX6000-Ada-3Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170C"/>
    <profileSize>0xc0000000</profileSize><framebuffer>0xb8000000</framebuffer><fbReservation>0x6000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="944" name="NVIDIA RTX6000-Ada-4Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170D"/>
    <profileSize>0x100000000</profileSize><framebuffer>0xf0000000</framebuffer><fbReservation>0xe000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="945" name="NVIDIA RTX6000-Ada-6Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170E"/>
    <profileSize>0x180000000</profileSize><framebuffer>0x170000000</framebuffer><fbReservation>0xc000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="946" name="NVIDIA RTX6000-Ada-8Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170F"/>
    <profileSize>0x200000000</profileSize><framebuffer>0x1e8000000</framebuffer><fbReservation>0x14000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="947" name="NVIDIA RTX6000-Ada-12Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1710"/>
    <profileSize>0x300000000</profileSize><framebuffer>0x2e0000000</framebuffer><fbReservation>0x18000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="948" name="NVIDIA RTX6000-Ada-16Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1711"/>
    <profileSize>0x400000000</profileSize><framebuffer>0x3d8000000</framebuffer><fbReservation>0x20000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="949" name="NVIDIA RTX6000-Ada-24Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1712"/>
    <profileSize>0x600000000</profileSize><framebuffer>0x5c0000000</framebuffer><fbReservation>0x30000000</fbReservation><gspHeapSize>0x10000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="950" name="NVIDIA RTX6000-Ada-48Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1713"/>
    <profileSize>0xc00000000</profileSize><framebuffer>0xb80000000</framebuffer><fbReservation>0x60000000</fbReservation><gspHeapSize>0x20000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1035" name="NVIDIA RTX5000-Ada-32Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B2" subsystemVendorId="0x10de" subsystemId="0x1828"/>
    <profileSize>0x800000000</profileSize><framebuffer>0x780000000</framebuffer><fbReservation>0x60000000</fbReservation><gspHeapSize>0x20000000</gspHeapSize>
  </vgpuType>

  <vgpuType id="1519" name="NVIDIA RTX Pro 6000 Blackwell DC-3Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x218B"/>
    <profileSize>0xc0000000</profileSize><framebuffer>0xb8000000</framebuffer><fbReservation>0x6000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1521" name="NVIDIA RTX Pro 6000 Blackwell DC-4Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x218D"/>
    <profileSize>0x100000000</profileSize><framebuffer>0xf0000000</framebuffer><fbReservation>0xe000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1523" name="NVIDIA RTX Pro 6000 Blackwell DC-6Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x218F"/>
    <profileSize>0x180000000</profileSize><framebuffer>0x170000000</framebuffer><fbReservation>0xe000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1525" name="NVIDIA RTX Pro 6000 Blackwell DC-8Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2191"/>
    <profileSize>0x200000000</profileSize><framebuffer>0x1e8000000</framebuffer><fbReservation>0x14000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1528" name="NVIDIA RTX Pro 6000 Blackwell DC-12Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2194"/>
    <profileSize>0x300000000</profileSize><framebuffer>0x2e0000000</framebuffer><fbReservation>0x1c000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1531" name="NVIDIA RTX Pro 6000 Blackwell DC-16Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2197"/>
    <profileSize>0x400000000</profileSize><framebuffer>0x3d8000000</framebuffer><fbReservation>0x20000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1534" name="NVIDIA RTX Pro 6000 Blackwell DC-24Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x219A"/>
    <profileSize>0x600000000</profileSize><framebuffer>0x5c0000000</framebuffer><fbReservation>0x38000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1537" name="NVIDIA RTX Pro 6000 Blackwell DC-32Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x219D"/>
    <profileSize>0x800000000</profileSize><framebuffer>0x7b0000000</framebuffer><fbReservation>0x40000000</fbReservation><gspHeapSize>0x10000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1540" name="NVIDIA RTX Pro 6000 Blackwell DC-48Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x21A0"/>
    <profileSize>0xc00000000</profileSize><framebuffer>0xb88000000</framebuffer><fbReservation>0x68000000</fbReservation><gspHeapSize>0x10000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1543" name="NVIDIA RTX Pro 6000 Blackwell DC-96Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x21A3"/>
    <profileSize>0x1800000000</profileSize><framebuffer>0x1730000000</framebuffer><fbReservation>0xb0000000</fbReservation><gspHeapSize>0x20000000</gspHeapSize>
  </vgpuType>

  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="524"><maxVgpus>32</maxVgpus><digest type="signature">sig524</digest></supportedVgpu>
    <supportedVgpu vgpuId="525"><maxVgpus>24</maxVgpus><digest type="signature">sig525</digest></supportedVgpu>
    <supportedVgpu vgpuId="526"><maxVgpus>16</maxVgpus><digest type="signature">sig526</digest></supportedVgpu>
    <supportedVgpu vgpuId="527"><maxVgpus>12</maxVgpus><digest type="signature">sig527</digest></supportedVgpu>
    <supportedVgpu vgpuId="528"><maxVgpus>8</maxVgpus><digest type="signature">sig528</digest></supportedVgpu>
    <supportedVgpu vgpuId="529"><maxVgpus>6</maxVgpus><digest type="signature">sig529</digest></supportedVgpu>
    <supportedVgpu vgpuId="530"><maxVgpus>4</maxVgpus><digest type="signature">sig530</digest></supportedVgpu>
    <supportedVgpu vgpuId="531"><maxVgpus>3</maxVgpus><digest type="signature">sig531</digest></supportedVgpu>
    <supportedVgpu vgpuId="532"><maxVgpus>2</maxVgpus><digest type="signature">sig532</digest></supportedVgpu>
    <supportedVgpu vgpuId="533"><maxVgpus>1</maxVgpus><digest type="signature">sig533</digest></supportedVgpu>
  </pgpu>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2238" subsystemVendorId="0x10de" subsystemId="0x1677"/>
    <supportedVgpu vgpuId="804"><maxVgpus>2</maxVgpus><digest type="signature">sig804-a10m-10q</digest></supportedVgpu>
    <supportedVgpu vgpuId="805"><maxVgpus>1</maxVgpus><digest type="signature">sig805-a10m-20q</digest></supportedVgpu>
  </pgpu>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="941"><maxVgpus>32</maxVgpus><digest type="signature">sig941</digest></supportedVgpu>
    <supportedVgpu vgpuId="942"><maxVgpus>24</maxVgpus><digest type="signature">sig942</digest></supportedVgpu>
    <supportedVgpu vgpuId="943"><maxVgpus>16</maxVgpus><digest type="signature">sig943</digest></supportedVgpu>
    <supportedVgpu vgpuId="944"><maxVgpus>12</maxVgpus><digest type="signature">sig944</digest></supportedVgpu>
    <supportedVgpu vgpuId="945"><maxVgpus>8</maxVgpus><digest type="signature">sig945</digest></supportedVgpu>
    <supportedVgpu vgpuId="946"><maxVgpus>6</maxVgpus><digest type="signature">sig946</digest></supportedVgpu>
    <supportedVgpu vgpuId="947"><maxVgpus>4</maxVgpus><digest type="signature">sig947</digest></supportedVgpu>
    <supportedVgpu vgpuId="948"><maxVgpus>3</maxVgpus><digest type="signature">sig948</digest></supportedVgpu>
    <supportedVgpu vgpuId="949"><maxVgpus>2</maxVgpus><digest type="signature">sig949</digest></supportedVgpu>
    <supportedVgpu vgpuId="950"><maxVgpus>1</maxVgpus><digest type="signature">sig950</digest></supportedVgpu>
  </pgpu>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B2" subsystemVendorId="0x10de" subsystemId="0x17FA"/>
    <supportedVgpu vgpuId="1035"><maxVgpus>1</maxVgpus><digest type="signature">sig1035-rtx5000-32q</digest></supportedVgpu>
  </pgpu>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x204E"/>
    <supportedVgpu vgpuId="1519"><maxVgpus>32</maxVgpus><digest type="signature">sig1519</digest></supportedVgpu>
    <supportedVgpu vgpuId="1521"><maxVgpus>24</maxVgpus><digest type="signature">sig1521</digest></supportedVgpu>
    <supportedVgpu vgpuId="1523"><maxVgpus>16</maxVgpus><digest type="signature">sig1523</digest></supportedVgpu>
    <supportedVgpu vgpuId="1525"><maxVgpus>12</maxVgpus><digest type="signature">sig1525</digest></supportedVgpu>
    <supportedVgpu vgpuId="1528"><maxVgpus>8</maxVgpus><digest type="signature">sig1528</digest></supportedVgpu>
    <supportedVgpu vgpuId="1531"><maxVgpus>6</maxVgpus><digest type="signature">sig1531</digest></supportedVgpu>
    <supportedVgpu vgpuId="1534"><maxVgpus>4</maxVgpus><digest type="signature">sig1534</digest></supportedVgpu>
    <supportedVgpu vgpuId="1537"><maxVgpus>3</maxVgpus><digest type="signature">sig1537</digest></supportedVgpu>
    <supportedVgpu vgpuId="1540"><maxVgpus>2</maxVgpus><digest type="signature">sig1540</digest></supportedVgpu>
    <supportedVgpu vgpuId="1543"><maxVgpus>1</maxVgpus><digest type="signature">sig1543</digest></supportedVgpu>
  </pgpu>
</vgpuconfig>`

func assertWellFormedXML(t *testing.T, data []byte) {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("scaled XML is not well-formed: %v", err)
		}
	}
}

func TestNominalMemRoundingAndAda1QFitCount(t *testing.T) {
	// Exact-GiB ceiling rounding (matches real VBIOS-floored memory.total values).
	for _, tc := range []struct {
		fbMiB   int
		wantGiB int
		wantMiB int
	}{
		{0, 0, 0},
		{6144, 6, 6144},
		{8192, 8, 8192},
		{10234, 10, 10240},
		{12282, 12, 12288},
		{16303, 16, 16384},
		{16311, 16, 16384},
		{20470, 20, 20480},
		{24564, 24, 24576},
		{32607, 32, 32768},
		{49140, 48, 49152},
		{65500, 64, 65536},
		{98250, 96, 98304},
	} {
		if got := NominalMemGiB(tc.fbMiB); got != tc.wantGiB {
			t.Fatalf("NominalMemGiB(%d) = %d, want %d", tc.fbMiB, got, tc.wantGiB)
		}
		if got := NominalMemMiB(tc.fbMiB); got != tc.wantMiB {
			t.Fatalf("NominalMemMiB(%d) = %d, want %d", tc.fbMiB, got, tc.wantMiB)
		}
	}

	// Ada 1Q (id=941): fb(1024M) + res(0M) + gsp(32M) = 1056 MiB > 1024 MiB.
	ada1Q := VGPUProfile{
		ID:               941,
		Name:             "NVIDIA RTX6000-Ada-1Q",
		ProfileSizeMiB:   1024,
		FramebufferMiB:   1024,
		FBReservationMiB: 0,
		GSPHeapMiB:       32,
		IsQType:          true,
	}
	for _, tc := range []struct {
		fbMiB int
		want  int
	}{
		{6144, 5},   // 6G: floor(6144/1056) = 5
		{8192, 7},   // 8G: floor(8192/1056) = 7
		{10240, 9},  // 10G: floor(10240/1056) = 9
		{12282, 11}, // 12G: floor(12288/1056) = 11
		{16384, 15}, // 16G: floor(16384/1056) = 15
		{20480, 19}, // 20G: floor(20480/1056) = 19
		{24564, 23}, // 24G: floor(24576/1056) = 23
		{32768, 31}, // 32G: floor(32768/1056) = 31
		{49152, 32}, // 48G: floor(49152/1056) = 46 -> clamped to VFsMax (32)
	} {
		if got := FitCount(ada1Q, tc.fbMiB); got != tc.want {
			t.Fatalf("FitCount(Ada 1Q, %d MiB) = %d, want %d", tc.fbMiB, got, tc.want)
		}
	}
}

func TestScaleVGPUConfigXML_Gap2Tier1StockAnchors(t *testing.T) {
	pfAmp, _ := devices.ParsePF("0000:01:00.0")
	pfAda, _ := devices.ParsePF("0000:03:00.0")

	cases := []struct {
		name         string
		card         CardInfo
		wantAnchorID int
		wantName     string
		wantSig      string
		wantSubsys   uint16
		wantProfMiB  int
	}{
		{
			name:         "Ampere 10G -> Tier 1 id=804 (A10M-10Q)",
			card:         CardInfo{BDF: pfAmp, Device: devices.Entry(0x2206), FBTotalMiB: 10234},
			wantAnchorID: 804,
			wantName:     "NVIDIA A10M-10Q",
			wantSig:      "sig804-a10m-10q",
			wantSubsys:   0x100A,
			wantProfMiB:  10240,
		},
		{
			name:         "Ampere 20G -> Tier 1 id=805 (A10M-20Q)",
			card:         CardInfo{BDF: pfAmp, Device: devices.Entry(0x2206), FBTotalMiB: 20470},
			wantAnchorID: 805,
			wantName:     "NVIDIA A10M-20Q",
			wantSig:      "sig805-a10m-20q",
			wantSubsys:   0x1014,
			wantProfMiB:  20480,
		},
		{
			name:         "Ada 32G -> Tier 1 id=1035 (RTX5000-Ada-32Q)",
			card:         CardInfo{BDF: pfAda, Device: devices.Entry(0x2684), FBTotalMiB: 32700},
			wantAnchorID: 1035,
			wantName:     "NVIDIA RTX5000-Ada-32Q",
			wantSig:      "sig1035-rtx5000-32q",
			wantSubsys:   0x1020,
			wantProfMiB:  32768,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ScaleVGPUConfigXML([]byte(realisticStockVGPUConfigXML), []CardInfo{tc.card})
			if err != nil {
				t.Fatalf("ScaleVGPUConfigXML: %v", err)
			}
			assertWellFormedXML(t, res.XML)

			sec := res.Sections[0]
			if sec.Subsystem != tc.wantSubsys {
				t.Fatalf("Subsystem = 0x%04X, want 0x%04X", sec.Subsystem, tc.wantSubsys)
			}
			if sec.AnchorTypeID != tc.wantAnchorID || sec.AnchorTier != 1 {
				t.Fatalf("Anchor = (id=%d tier=%d), want (id=%d tier=1)", sec.AnchorTypeID, sec.AnchorTier, tc.wantAnchorID)
			}

			// Verify anchor option exists with Instances == 1 and exact ProfileSizeMiB.
			foundOpt := false
			for _, o := range res.CardOptions[tc.card.BDF] {
				if o.ID == tc.wantAnchorID {
					foundOpt = true
					if o.Instances != 1 || o.ProfileSizeMiB != tc.wantProfMiB || o.Name != tc.wantName || !o.IsQType {
						t.Fatalf("anchor option = %+v, want ID=%d Name=%q Prof=%d Inst=1 IsQType=true",
							o, tc.wantAnchorID, tc.wantName, tc.wantProfMiB)
					}
				}
			}
			if !foundOpt {
				t.Fatalf("anchor option %d missing from CardOptions: %+v", tc.wantAnchorID, res.CardOptions[tc.card.BDF])
			}

			// Verify <supportedVgpu> inside the rewritten <pgpu> has maxVgpus=1 and preserved digest.
			xmlStr := string(res.XML)
			if !strings.Contains(xmlStr, tc.wantSig) {
				t.Fatalf("scaled XML missing preserved Tier-1 digest %q", tc.wantSig)
			}
			// Verify no synthetic >=9000 vgpuType was emitted for Tier-1 cards.
			reparsed, err := ParseVGPUProfiles(res.XML)
			if err != nil {
				t.Fatalf("ParseVGPUProfiles(Tier-1 output): %v", err)
			}
			for id := range reparsed {
				if id >= 9000 {
					t.Fatalf("Tier-1 case unexpectedly synthesized vgpuType id=%d", id)
				}
			}
			// Verify ParseScaledCardOptions round-trips identically to CardOptions.
			roundTripped, err := ParseScaledCardOptions(res.XML, tc.card)
			if err != nil {
				t.Fatalf("ParseScaledCardOptions: %v", err)
			}
			if !reflect.DeepEqual(roundTripped, res.CardOptions[tc.card.BDF]) {
				t.Fatalf("ParseScaledCardOptions mismatch:\ngot:  %+v\nwant: %+v", roundTripped, res.CardOptions[tc.card.BDF])
			}
			// Verify 1-VF DefaultTypeFor selects the exact-GiB anchor (no lost VRAM!).
			if def1 := DefaultTypeFor(tc.card, 1, res.CardOptions[tc.card.BDF]); def1 != tc.wantAnchorID {
				t.Fatalf("DefaultTypeFor(1 VF) = %d, want exact-GiB anchor %d", def1, tc.wantAnchorID)
			}
		})
	}
}

func TestScaleVGPUConfigXML_Gap2Tier2SynthesizedFallback(t *testing.T) {
	pfAmp, _ := devices.ParsePF("0000:01:00.0")
	pfAda, _ := devices.ParsePF("0000:03:00.0")
	pfBW, _ := devices.ParsePF("0000:04:00.0")

	cases := []struct {
		name         string
		card         CardInfo
		wantAnchorID int
		wantProfMiB  int
		wantFBMiB    int // (nominalGiB*1024 - tmplRes - tmplGSP) aligned down to 64 MiB
		wantSubsys   uint16
	}{
		{
			name:         "Ampere 32G -> Tier 2 id=9032",
			card:         CardInfo{BDF: pfAmp, Device: devices.Entry(0x2204), FBTotalMiB: 32700},
			wantAnchorID: 9032,
			wantProfMiB:  32768,
			wantFBMiB:    31168, // 32768 - 1600 - 0 = 31168 (64 MiB aligned)
			wantSubsys:   0x1020,
		},
		{
			name:         "Ada 20G -> Tier 2 id=9120",
			card:         CardInfo{BDF: pfAda, Device: devices.Entry(0x2783), FBTotalMiB: 20470},
			wantAnchorID: 9120,
			wantProfMiB:  20480,
			wantFBMiB:    19840, // 20480 - 512 - 128 = 19840 (64 MiB aligned)
			wantSubsys:   0x1014,
		},
		{
			name:         "Blackwell 10G -> Tier 2 id=9210",
			card:         CardInfo{BDF: pfBW, Device: devices.Entry(0x2d04), FBTotalMiB: 10200},
			wantAnchorID: 9210,
			wantProfMiB:  10240,
			wantFBMiB:    9856, // 10240 - 320 - 64 = 9856 (64 MiB aligned)
			wantSubsys:   0x100A,
		},
		{
			name:         "Blackwell 20G -> Tier 2 id=9220",
			card:         CardInfo{BDF: pfBW, Device: devices.Entry(0x2d04), FBTotalMiB: 20450},
			wantAnchorID: 9220,
			wantProfMiB:  20480,
			wantFBMiB:    19840, // 20480 - 512 - 128 = 19840 (64 MiB aligned)
			wantSubsys:   0x1014,
		},
		{
			name:         "Blackwell 64G VRAM-modded -> Tier 2 id=9264",
			card:         CardInfo{BDF: pfBW, Device: devices.Entry(0x2b85), FBTotalMiB: 65500},
			wantAnchorID: 9264,
			wantProfMiB:  65536,
			wantFBMiB:    63616, // 65536 - 1664 - 256 = 63616 (64 MiB aligned)
			wantSubsys:   0x1040,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ScaleVGPUConfigXML([]byte(realisticStockVGPUConfigXML), []CardInfo{tc.card})
			if err != nil {
				t.Fatalf("ScaleVGPUConfigXML: %v", err)
			}
			assertWellFormedXML(t, res.XML)

			sec := res.Sections[0]
			if sec.Subsystem != tc.wantSubsys {
				t.Fatalf("Subsystem = 0x%04X, want 0x%04X", sec.Subsystem, tc.wantSubsys)
			}
			if sec.AnchorTypeID != tc.wantAnchorID || sec.AnchorTier != 2 {
				t.Fatalf("Anchor = (id=%d tier=%d), want (id=%d tier=2)", sec.AnchorTypeID, sec.AnchorTier, tc.wantAnchorID)
			}

			// Re-parse the emitted XML and verify synthesized <vgpuType> metadata.
			reparsed, err := ParseVGPUProfiles(res.XML)
			if err != nil {
				t.Fatalf("re-parse scaled XML: %v", err)
			}
			sp, ok := reparsed[tc.wantAnchorID]
			if !ok {
				t.Fatalf("synthesized <vgpuType id=%d> missing from scaled XML", tc.wantAnchorID)
			}
			if sp.ProfileSizeMiB != tc.wantProfMiB || sp.FramebufferMiB != tc.wantFBMiB {
				t.Fatalf("synthesized profile %d: prof=%d fb=%d, want prof=%d fb=%d",
					tc.wantAnchorID, sp.ProfileSizeMiB, sp.FramebufferMiB, tc.wantProfMiB, tc.wantFBMiB)
			}
			if sp.FramebufferMiB%64 != 0 {
				t.Fatalf("synthesized framebuffer %d MiB is not 64 MiB aligned", sp.FramebufferMiB)
			}
			if !sp.IsQType {
				t.Fatalf("synthesized profile name %q must classify as Q-type", sp.Name)
			}
			if FitCount(sp, tc.card.FBTotalMiB) != 1 {
				t.Fatalf("FitCount(synthesized %d) = %d, want 1", tc.wantAnchorID, FitCount(sp, tc.card.FBTotalMiB))
			}

			// Verify synthesized <vgpuType> appears BEFORE <pgpu> in top-level NVIDIA XML.
			xmlStr := string(res.XML)
			vgpuDefPos := strings.Index(xmlStr, `<vgpuType id="`+strconv.Itoa(tc.wantAnchorID)+`"`)
			firstPGPUPos := strings.Index(xmlStr, `<pgpu `)
			if vgpuDefPos < 0 || firstPGPUPos < 0 || vgpuDefPos > firstPGPUPos {
				t.Fatalf("synthesized <vgpuType id=%d> must precede first <pgpu> (def=%d pgpu=%d)",
					tc.wantAnchorID, vgpuDefPos, firstPGPUPos)
			}
		})
	}
}

func TestScaleVGPUConfigXML_ExactStockSizesSkipAnchorInsertion(t *testing.T) {
	pf, _ := devices.ParsePF("0000:03:00.0")
	exactCases := []struct {
		name  string
		devID uint16
		fbMiB int
	}{
		{"Ampere 6G", 0x2503, 6144},
		{"Ampere 8G", 0x2484, 8192},
		{"Ampere 12G", 0x2503, 12288},
		{"Ampere 16G", 0x2484, 16384},
		{"Ampere 24G", 0x2204, 24576},
		{"Ampere 48G", 0x2204, 49152},
		{"Ada 8G", 0x2860, 8192},
		{"Ada 12G", 0x2783, 12282},
		{"Ada 16G", 0x2704, 16384},
		{"Ada 24G", 0x2684, 24564},
		{"Ada 48G", 0x2684, 49152},
		{"Blackwell 12G", 0x2d04, 12288},
		{"Blackwell 16G", 0x2d04, 16311},
		{"Blackwell 24G", 0x2b85, 24576},
		{"Blackwell 32G", 0x2b85, 32607},
		{"Blackwell 48G", 0x2b85, 49152},
		{"Blackwell 96G", 0x2bb5, 98304},
	}

	for _, tc := range exactCases {
		t.Run(tc.name, func(t *testing.T) {
			card := CardInfo{BDF: pf, Device: devices.Entry(tc.devID), FBTotalMiB: tc.fbMiB}
			res, err := ScaleVGPUConfigXML([]byte(realisticStockVGPUConfigXML), []CardInfo{card})
			if err != nil {
				t.Fatalf("ScaleVGPUConfigXML: %v", err)
			}
			sec := res.Sections[0]
			if sec.AnchorTypeID != 0 || sec.AnchorTier != 0 {
				t.Fatalf("%s unexpectedly inserted anchor id=%d tier=%d", tc.name, sec.AnchorTypeID, sec.AnchorTier)
			}
		})
	}
}

func TestScaleVGPUConfigXML_RealVendorXMLIfPresent(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real vgpuConfig.xml corpus verification")
	}
	paths := []string{
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "vgpuConfig.xml"),
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "vgpuConfig.xml"),
	}
	pf1, _ := devices.ParsePF("0000:01:00.0")
	pf2, _ := devices.ParsePF("0000:02:00.0")
	pf3, _ := devices.ParsePF("0000:03:00.0")
	pf4, _ := devices.ParsePF("0000:04:00.0")
	pf5, _ := devices.ParsePF("0000:05:00.0")

	cards := []CardInfo{
		{BDF: pf1, Device: devices.Entry(0x2206), FBTotalMiB: 10234}, // Ampere 10G -> Tier 1 (804)
		{BDF: pf2, Device: devices.Entry(0x2204), FBTotalMiB: 20470}, // Ampere 20G -> Tier 1 (805)
		{BDF: pf3, Device: devices.Entry(0x2684), FBTotalMiB: 32700}, // Ada 32G -> Tier 1 (1035)
		{BDF: pf4, Device: devices.Entry(0x2783), FBTotalMiB: 20470}, // Ada 20G -> Tier 2 (9120)
		{BDF: pf5, Device: devices.Entry(0x2b85), FBTotalMiB: 65500}, // Blackwell 64G -> Tier 2 (9264)
	}

	anyFound := false
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		anyFound = true
		res, err := ScaleVGPUConfigXML(data, cards)
		if err != nil {
			t.Fatalf("ScaleVGPUConfigXML(%s): %v", p, err)
		}
		assertWellFormedXML(t, res.XML)
		reparsed, err := ParseVGPUProfiles(res.XML)
		if err != nil {
			t.Fatalf("ParseVGPUProfiles(%s output): %v", p, err)
		}
		if _, ok := reparsed[9120]; !ok {
			t.Fatalf("%s: missing Tier-2 Ada 20G anchor 9120 in reparsed output", p)
		}
		if _, ok := reparsed[9264]; !ok {
			t.Fatalf("%s: missing Tier-2 Blackwell 64G anchor 9264 in reparsed output", p)
		}
		wantAnchors := map[devices.BDF]struct {
			id   int
			tier int
			prs  int
		}{
			pf1: {804, 1, 10},
			pf2: {805, 1, 20},
			pf3: {1035, 1, 32},
			pf4: {9120, 2, 20},
			pf5: {9264, 2, 64},
		}
		for _, sec := range res.Sections {
			want := wantAnchors[sec.Representative]
			if sec.AnchorTypeID != want.id || sec.AnchorTier != want.tier {
				t.Fatalf("%s %s: anchor=(id=%d tier=%d), want (id=%d tier=%d)",
					p, sec.Representative, sec.AnchorTypeID, sec.AnchorTier, want.id, want.tier)
			}
			prs, _ := ComputeHeterogeneousSlots(sec.Generation, sec.Options, sec.LimitMiB)
			if prs != want.prs {
				t.Fatalf("%s %s: prs=%d, want %d", p, sec.Representative, prs, want.prs)
			}
		}

		// Also verify ALL 24 (6G..32G x Ampere/Ada/Blackwell) + 5 VRAM-modded cells
		// in a single multi-card ScaleVGPUConfigXML call against each real vendor XML:
		// prs==nominalGiB, 0 OOB, 0 dup IDs, 0 self-overlaps, and ParseScaledCardOptions round-trip!
		genMatrix := []struct {
			name  string
			gen   devices.Generation
			devID uint16
			vrams []int
		}{
			{"Ampere", devices.GenAmpere, 0x2204, []int{6, 8, 10, 12, 16, 20, 24, 32, 48}},
			{"Ada", devices.GenAda, 0x2783, []int{6, 8, 10, 12, 16, 20, 24, 32, 48}},
			{"Blackwell", devices.GenBlackwell, 0x2d04, []int{6, 8, 10, 12, 16, 20, 24, 32, 48, 64, 96}},
		}
		type matrixCell struct {
			name string
			gen  devices.Generation
			gib  int
			card CardInfo
		}
		var cells []matrixCell
		var allCards []CardInfo
		busIdx := 0x10
		for _, gm := range genMatrix {
			for _, gib := range gm.vrams {
				bdf, _ := devices.ParsePF("0000:" + strconv.FormatInt(int64(busIdx), 16) + ":00.0")
				busIdx++
				c := CardInfo{BDF: bdf, Device: devices.Entry(gm.devID), FBTotalMiB: gib*1024 - 12}
				cells = append(cells, matrixCell{name: gm.name, gen: gm.gen, gib: gib, card: c})
				allCards = append(allCards, c)
			}
		}
		allRes, err := ScaleVGPUConfigXML(data, allCards)
		if err != nil {
			t.Fatalf("%s all-29-cells ScaleVGPUConfigXML: %v", p, err)
		}
		assertWellFormedXML(t, allRes.XML)
		for _, cell := range cells {
			opts := allRes.CardOptions[cell.card.BDF]
			rt, err := ParseScaledCardOptions(allRes.XML, cell.card)
			if err != nil {
				t.Fatalf("%s %s %dG: ParseScaledCardOptions: %v", p, cell.name, cell.gib, err)
			}
			if !reflect.DeepEqual(rt, opts) {
				t.Fatalf("%s %s %dG: ParseScaledCardOptions mismatch (got %d opts, want %d)", p, cell.name, cell.gib, len(rt), len(opts))
			}
			prs, slots := ComputeHeterogeneousSlots(cell.gen, opts, cell.card.FBTotalMiB)
			if prs != cell.gib {
				t.Fatalf("%s %s %dG: prs=%d, want %d", p, cell.name, cell.gib, prs, cell.gib)
			}
			for _, opt := range opts {
				ps := opt.ProfileSizeMiB / 1024
				s := slots[opt.ID]
				if len(s) == 0 {
					t.Fatalf("%s %s %dG type %d (%s): empty slots", p, cell.name, cell.gib, opt.ID, opt.Name)
				}
				seen := make(map[int]bool, len(s))
				for _, pid := range s {
					if pid < 0 || pid+ps > prs {
						t.Fatalf("%s %s %dG type %d (%s): OOB pid=%d ps=%d prs=%d", p, cell.name, cell.gib, opt.ID, opt.Name, pid, ps, prs)
					}
					if seen[pid] {
						t.Fatalf("%s %s %dG type %d (%s): dup pid=%d", p, cell.name, cell.gib, opt.ID, opt.Name, pid)
					}
					seen[pid] = true
				}
				sorted := append([]int(nil), s...)
				sort.Ints(sorted)
				for i := 1; i < len(sorted); i++ {
					if sorted[i-1]+ps > sorted[i] {
						t.Fatalf("%s %s %dG type %d (%s): self-overlap %d+%d > %d in %v",
							p, cell.name, cell.gib, opt.ID, opt.Name, sorted[i-1], ps, sorted[i], sorted)
					}
				}
			}
		}
	}
	if !anyFound {
		t.Skip("real NVIDIA vgpuConfig.xml trees not present in this environment")
	}
}

func TestScaleVGPUConfigXML_MultiCardSameGenOddVRAMAndWrapper(t *testing.T) {
	pf1, _ := devices.ParsePF("0000:03:00.0")
	pf2, _ := devices.ParsePF("0000:04:00.0")
	cards := []CardInfo{
		{BDF: pf1, Device: devices.Entry(0x2783), FBTotalMiB: 10230}, // Ada 10G -> Tier 2 9110
		{BDF: pf2, Device: devices.Entry(0x2783), FBTotalMiB: 20470}, // Ada 20G -> Tier 2 9120
	}
	res, err := ScaleVGPUConfigXML([]byte(realisticStockVGPUConfigXML), cards)
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(Ada 10G + 20G): %v", err)
	}
	assertWellFormedXML(t, res.XML)
	if len(res.Sections) != 2 {
		t.Fatalf("len(Sections) = %d, want 2", len(res.Sections))
	}
	if res.Sections[0].AnchorTypeID != 9110 || res.Sections[1].AnchorTypeID != 9120 {
		t.Fatalf("anchors = (%d, %d), want (9110, 9120)", res.Sections[0].AnchorTypeID, res.Sections[1].AnchorTypeID)
	}
	for _, c := range cards {
		rt, err := ParseScaledCardOptions(res.XML, c)
		if err != nil {
			t.Fatalf("ParseScaledCardOptions(%s): %v", c.BDF, err)
		}
		if !reflect.DeepEqual(rt, res.CardOptions[c.BDF]) {
			t.Fatalf("ParseScaledCardOptions(%s) mismatch", c.BDF)
		}
	}

	// Verify <vgpuTypes> wrapper placement when XML uses explicit <vgpuTypes>...</vgpuTypes>.
	wrappedXML := `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="946" name="NVIDIA RTX6000-Ada-8Q" class="Quadro">
      <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x170F"/>
      <profileSize>0x200000000</profileSize><framebuffer>0x1e8000000</framebuffer><fbReservation>0x14000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
    </vgpuType>
  </vgpuTypes>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="946"><maxVgpus>6</maxVgpus><digest type="signature">sig946</digest></supportedVgpu>
  </pgpu>
</vgpuconfig>`
	wrappedRes, err := ScaleVGPUConfigXML([]byte(wrappedXML), []CardInfo{cards[0]})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(wrapped): %v", err)
	}
	assertWellFormedXML(t, wrappedRes.XML)
	wStr := string(wrappedRes.XML)
	synthPos := strings.Index(wStr, `<vgpuType id="9110"`)
	closeWrapPos := strings.Index(wStr, `</vgpuTypes>`)
	if synthPos < 0 || closeWrapPos < 0 || synthPos > closeWrapPos {
		t.Fatalf("synthesized vgpuType must be inside </vgpuTypes> wrapper (synth=%d close=%d)", synthPos, closeWrapPos)
	}
}

func TestScaleVGPUConfigXML_OrphanMIGDropWithOddVRAMAnchor(t *testing.T) {
	// 20G Blackwell with orphaned MIG DC-1-2Q (id=1540, group 0) whose 96Q anchor (id=1544, group 0)
	// is dropped by VRAM filtering: orphaned MIG MUST still be dropped while Tier-2 9220 is inserted.
	migXML := `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="1521" name="NVIDIA RTX Pro 6000 Blackwell DC-4Q"><profileSize>0x100000000</profileSize><framebuffer>0xf0000000</framebuffer><fbReservation>0xe000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1525" name="NVIDIA RTX Pro 6000 Blackwell DC-8Q"><profileSize>0x200000000</profileSize><framebuffer>0x1e8000000</framebuffer><fbReservation>0x14000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1531" name="NVIDIA RTX Pro 6000 Blackwell DC-16Q"><profileSize>0x400000000</profileSize><framebuffer>0x3d8000000</framebuffer><fbReservation>0x20000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1540" name="NVIDIA RTX Pro 6000 Blackwell DC-1-2Q"><profileSize>0x80000000</profileSize><framebuffer>0x74000000</framebuffer><fbReservation>0xc000000</fbReservation><gpuInstanceSize>1</gpuInstanceSize><maxInstancePerGI>12</maxInstancePerGI></vgpuType>
  <vgpuType id="1544" name="NVIDIA RTX Pro 6000 Blackwell DC-96Q"><profileSize>0x1800000000</profileSize><framebuffer>0x1730000000</framebuffer><fbReservation>0xb0000000</fbReservation><gspHeapSize>0x20000000</gspHeapSize><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>1</maxInstancePerGI></vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10DE" deviceId="0x2BB5" subsystemVendorId="0x10DE" subsystemId="0x204E"/>
    <supportedVgpu vgpuId="1521"><maxVgpus>24</maxVgpus><digest type="signature">sig1521</digest></supportedVgpu>
    <supportedVgpu vgpuId="1525"><maxVgpus>12</maxVgpus><digest type="signature">sig1525</digest></supportedVgpu>
    <supportedVgpu vgpuId="1531"><maxVgpus>6</maxVgpus><digest type="signature">sig1531</digest></supportedVgpu>
    <supportedVgpu vgpuId="1540"><maxVgpus>12</maxVgpus><digest type="signature">sig1540</digest></supportedVgpu>
    <supportedVgpu vgpuId="1544"><maxVgpus>1</maxVgpus><digest type="signature">sig1544</digest></supportedVgpu>
  </pgpu>
</vgpuconfig>`

	pf, _ := devices.ParsePF("0000:04:00.0")
	card20 := CardInfo{BDF: pf, Device: devices.Entry(0x2d04), FBTotalMiB: 20450}
	res, err := ScaleVGPUConfigXML([]byte(migXML), []CardInfo{card20})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(20G BW + MIG): %v", err)
	}
	assertWellFormedXML(t, res.XML)
	xmlStr := string(res.XML)
	if strings.Contains(xmlStr, `vgpuId="1540"`) || strings.Contains(xmlStr, `vgpuId="1544"`) {
		t.Fatalf("expected orphaned MIG 1540 and oversized 1544 dropped on 20G Blackwell")
	}
	sec := res.Sections[0]
	if sec.Kept != 3 || sec.Dropped != 2 || sec.AnchorTypeID != 9220 || sec.AnchorTier != 2 {
		t.Fatalf("unexpected section summary: kept=%d dropped=%d anchor=(%d tier %d)",
			sec.Kept, sec.Dropped, sec.AnchorTypeID, sec.AnchorTier)
	}
	prs, _ := ComputeHeterogeneousSlots(devices.GenBlackwell, res.CardOptions[pf], card20.FBTotalMiB)
	if prs != 20 {
		t.Fatalf("20G Blackwell prs = %d, want 20", prs)
	}
}

func assertNoDuplicateVgpuTypeIDs(t *testing.T, xmlData []byte) map[int]int {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	counts := make(map[int]int)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode XML for duplicate check: %v", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "vgpuType" {
			continue
		}
		id, ok := parseXMLAttrInt(se.Attr, "id")
		if !ok {
			continue
		}
		counts[id]++
		if counts[id] > 1 {
			t.Fatalf("duplicate <vgpuType id=%d> in scaled XML", id)
		}
	}
	return counts
}

func assertValidBlackwellMIGSection(t *testing.T, xmlData []byte, card CardInfo, migOpts []VGPUMIGOption, wantFullSizes, wantHalfSizes, wantQuarterSizes []int) {
	t.Helper()
	reparsed, err := ParseVGPUProfiles(xmlData)
	if err != nil {
		t.Fatalf("ParseVGPUProfiles: %v", err)
	}
	rtMIG, err := ParseScaledCardMIGOptions(xmlData, card)
	if err != nil {
		t.Fatalf("ParseScaledCardMIGOptions: %v", err)
	}
	if !reflect.DeepEqual(rtMIG, migOpts) {
		t.Fatalf("ParseScaledCardMIGOptions mismatch:\ngot:  %+v\nwant: %+v", rtMIG, migOpts)
	}

	byPFlag := make(map[uint32][]VGPUMIGOption)
	for _, opt := range migOpts {
		pflag, ok := blackwellMIGPartitionFlagByID(opt.ID)
		if !ok || pflag != opt.PartitionFlag {
			t.Fatalf("MIG option %d (%s) pflag=0x%x not in stock 0x2BB5 pool", opt.ID, opt.Name, opt.PartitionFlag)
		}
		prof, ok := reparsed[opt.ID]
		if !ok {
			t.Fatalf("MIG <vgpuType id=%d> missing from reparsed XML", opt.ID)
		}
		if prof.GPUInstanceSize != opt.GPUInstanceSize || prof.GPUInstanceSize <= 0 {
			t.Fatalf("MIG id=%d gpuInstanceSize=%d, want %d", opt.ID, prof.GPUInstanceSize, opt.GPUInstanceSize)
		}
		if prof.MaxInstancePerGI != opt.MaxInstancePerGI || prof.MaxInstancePerGI < 1 {
			t.Fatalf("MIG id=%d maxInstancePerGI=%d, want %d", opt.ID, prof.MaxInstancePerGI, opt.MaxInstancePerGI)
		}
		if prof.ProfileSizeMiB != prof.FramebufferMiB+prof.FBReservationMiB+prof.GSPHeapMiB {
			t.Fatalf("MIG id=%d FB sum mismatch: prof=%d != fb=%d + res=%d + gsp=%d",
				opt.ID, prof.ProfileSizeMiB, prof.FramebufferMiB, prof.FBReservationMiB, prof.GSPHeapMiB)
		}
		if prof.ProfileSizeMiB%32 != 0 || prof.FramebufferMiB%32 != 0 || prof.FBReservationMiB%32 != 0 || prof.GSPHeapMiB%32 != 0 {
			t.Fatalf("MIG id=%d memory fields not 32 MiB aligned: prof=%d fb=%d res=%d gsp=%d",
				opt.ID, prof.ProfileSizeMiB, prof.FramebufferMiB, prof.FBReservationMiB, prof.GSPHeapMiB)
		}
		if prof.IsQType {
			t.Fatalf("MIG profile %q must not classify as non-MIG IsQType", prof.Name)
		}
		byPFlag[opt.PartitionFlag] = append(byPFlag[opt.PartitionFlag], opt)
	}

	// Verify every emitted partitionFlag group has a UNIQUE maxInstancePerGI == 1 anchor.
	for pflag, list := range byPFlag {
		anchors := 0
		for _, opt := range list {
			if opt.MaxInstancePerGI == 1 {
				anchors++
				if opt.ProfileSizeMiB/1024 != opt.GIMemoryGiB {
					t.Fatalf("pflag=0x%x anchor id=%d size=%dG != giMem=%dG", pflag, opt.ID, opt.ProfileSizeMiB/1024, opt.GIMemoryGiB)
				}
			}
		}
		if anchors != 1 {
			t.Fatalf("pflag=0x%x has %d maxInstancePerGI==1 anchors, want exactly 1 (%+v)", pflag, anchors, list)
		}
	}

	checkSizes := func(pflag uint32, label string, want []int) {
		var got []int
		for _, opt := range byPFlag[pflag] {
			got = append(got, opt.ProfileSizeMiB/1024)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s (pflag=0x%x) profile sizes GiB = %v, want %v", label, pflag, got, want)
		}
	}
	checkSizes(0x20, "FULL+gfx", wantFullSizes)
	checkSizes(0x45, "HALF+gfx", wantHalfSizes)
	checkSizes(0x8e, "QUARTER+gfx", wantQuarterSizes)
}

func TestScaleVGPUConfigXML_BlackwellMIG_SyntheticAndMultiCard(t *testing.T) {
	// Self-contained synthetic R620-like XML containing 0x2BB5 non-MIG + stock
	// Universal MIG templates (1546 QUARTER, 1564 HALF, 1576 FULL) so CI always
	// exercises Blackwell MIG scaling even without vendor trees on disk.
	bwMIGStockXML := `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <version>1.0</version>
  <vgpuType id="1521" name="NVIDIA RTX Pro 6000 Blackwell DC-4Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x218D"/>
    <profileSize>0x100000000</profileSize><framebuffer>0xf0000000</framebuffer><fbReservation>0xe000000</fbReservation><gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1525" name="NVIDIA RTX Pro 6000 Blackwell DC-8Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2191"/>
    <profileSize>0x200000000</profileSize><framebuffer>0x1e8000000</framebuffer><fbReservation>0x14000000</fbReservation><gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1531" name="NVIDIA RTX Pro 6000 Blackwell DC-16Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2197"/>
    <profileSize>0x400000000</profileSize><framebuffer>0x3d8000000</framebuffer><fbReservation>0x20000000</fbReservation><gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1537" name="NVIDIA RTX Pro 6000 Blackwell DC-32Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x219D"/>
    <profileSize>0x800000000</profileSize><framebuffer>0x7b0000000</framebuffer><fbReservation>0x40000000</fbReservation><gspHeapSize>0x10000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1546" name="NVIDIA RTX Pro 6000 Blackwell DC-1-2Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2160"/>
    <profileSize>0x80000000</profileSize><framebuffer>0x78000000</framebuffer><gspHeapSize>0x2000000</gspHeapSize><fbReservation>0x6000000</fbReservation>
    <numHeads>4</numHeads><cudaEnabled>1</cudaEnabled><gpuInstanceSize>1</gpuInstanceSize><maxInstancePerGI>12</maxInstancePerGI>
  </vgpuType>
  <vgpuType id="1564" name="NVIDIA RTX Pro 6000 Blackwell DC-2-12Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x2172"/>
    <profileSize>0x300000000</profileSize><framebuffer>0x2d8000000</framebuffer><gspHeapSize>0x4000000</gspHeapSize><fbReservation>0x24000000</fbReservation>
    <numHeads>4</numHeads><cudaEnabled>1</cudaEnabled><gpuInstanceSize>2</gpuInstanceSize><maxInstancePerGI>4</maxInstancePerGI>
  </vgpuType>
  <vgpuType id="1576" name="NVIDIA RTX Pro 6000 Blackwell DC-4-24Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x217E"/>
    <profileSize>0x600000000</profileSize><framebuffer>0x5c0000000</framebuffer><gspHeapSize>0x8000000</gspHeapSize><fbReservation>0x38000000</fbReservation>
    <numHeads>4</numHeads><cudaEnabled>1</cudaEnabled><gpuInstanceSize>4</gpuInstanceSize><maxInstancePerGI>4</maxInstancePerGI>
  </vgpuType>
  <vgpuType id="2280" name="NVIDIA RTX PRO 5000 72GB Blackwell-1-2Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x2BB3" subsystemVendorId="0x10de" subsystemId="0x2300"/>
    <profileSize>0x80000000</profileSize><framebuffer>0x78000000</framebuffer><gspHeapSize>0x2000000</gspHeapSize><fbReservation>0x6000000</fbReservation>
    <gpuInstanceSize>1</gpuInstanceSize><maxInstancePerGI>18</maxInstancePerGI>
  </vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x204E"/>
    <supportedVgpu vgpuId="1521"><maxVgpus>24</maxVgpus><digest type="signature">sig1521</digest></supportedVgpu>
    <supportedVgpu vgpuId="1525"><maxVgpus>12</maxVgpus><digest type="signature">sig1525</digest></supportedVgpu>
    <supportedVgpu vgpuId="1531"><maxVgpus>6</maxVgpus><digest type="signature">sig1531</digest></supportedVgpu>
    <supportedVgpu vgpuId="1537"><maxVgpus>3</maxVgpus><digest type="signature">sig1537</digest></supportedVgpu>
    <supportedVgpu vgpuId="1546"><maxVgpus>48</maxVgpus><digest type="signature">sig1546</digest></supportedVgpu>
    <supportedVgpu vgpuId="1564"><maxVgpus>8</maxVgpus><digest type="signature">sig1564</digest></supportedVgpu>
    <supportedVgpu vgpuId="1576"><maxVgpus>4</maxVgpus><digest type="signature">sig1576</digest></supportedVgpu>
  </pgpu>
</vgpuconfig>`

	pf16, _ := devices.ParsePF("0000:04:00.0")
	pf32, _ := devices.ParsePF("0000:05:00.0")
	card16 := CardInfo{BDF: pf16, Device: devices.Entry(0x2d04), FBTotalMiB: 16311}
	card32 := CardInfo{BDF: pf32, Device: devices.Entry(0x2b85), FBTotalMiB: 32607}

	// 1. Single 16G GB206 card.
	res16, err := ScaleVGPUConfigXML([]byte(bwMIGStockXML), []CardInfo{card16})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(16G): %v", err)
	}
	assertWellFormedXML(t, res16.XML)
	assertNoDuplicateVgpuTypeIDs(t, res16.XML)
	assertValidBlackwellMIGSection(t, res16.XML, card16, res16.CardMIGOptions[pf16],
		[]int{2, 4, 8, 16}, // FULL+gfx (16G)
		[]int{2, 4, 8},     // HALF+gfx (8G)
		[]int{2, 4},        // QUARTER+gfx (4G)
	)
	if def := DefaultTypeFor(card16, 4, res16.CardOptions[pf16]); def != 1521 {
		t.Fatalf("16G GB206 DefaultTypeFor(4) = %d, want non-MIG DC-4Q (1521)", def)
	}

	// 2. Multi-card mixed-VRAM Blackwell (16G + 32G): zero <vgpuType id> collisions!
	resMix, err := ScaleVGPUConfigXML([]byte(bwMIGStockXML), []CardInfo{card16, card32})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(16G+32G): %v", err)
	}
	assertWellFormedXML(t, resMix.XML)
	assertNoDuplicateVgpuTypeIDs(t, resMix.XML)
	assertValidBlackwellMIGSection(t, resMix.XML, card16, resMix.CardMIGOptions[pf16],
		[]int{2, 4, 8, 16},
		[]int{2, 4, 8},
		[]int{2, 4},
	)
	assertValidBlackwellMIGSection(t, resMix.XML, card32, resMix.CardMIGOptions[pf32],
		[]int{2, 4, 8, 12, 16, 32},
		[]int{2, 4, 8, 16},
		[]int{2, 4, 8},
	)

	seen16 := make(map[int]bool)
	for _, opt := range resMix.CardMIGOptions[pf16] {
		seen16[opt.ID] = true
	}
	for _, opt := range resMix.CardMIGOptions[pf32] {
		if seen16[opt.ID] {
			t.Fatalf("mixed-VRAM Blackwell 16G and 32G collided on MIG vgpuTypeId=%d", opt.ID)
		}
	}

	// 3. 96G Blackwell (RTX PRO 6000 Blackwell): sub-profile clamping prevents
	//    maxInstancePerGI > maxVgpus (e.g. FULL+gfx 2G would be 48 > VFsMax=32).
	pf96, _ := devices.ParsePF("0000:06:00.0")
	card96 := CardInfo{BDF: pf96, Device: devices.Entry(0x2bb5), FBTotalMiB: 98250}
	res96, err := ScaleVGPUConfigXML([]byte(bwMIGStockXML), []CardInfo{card96})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(96G): %v", err)
	}
	assertWellFormedXML(t, res96.XML)
	assertNoDuplicateVgpuTypeIDs(t, res96.XML)
	mOpts96 := res96.CardMIGOptions[pf96]
	if len(mOpts96) == 0 {
		t.Fatalf("96G Blackwell emitted 0 MIG options")
	}
	for _, opt := range mOpts96 {
		if opt.MaxInstancePerGI > opt.MaxVgpus {
			t.Fatalf("96G Blackwell MIG option %+v has maxInstancePerGI (%d) > maxVgpus (%d)", opt, opt.MaxInstancePerGI, opt.MaxVgpus)
		}
		if opt.MaxVgpus > devices.VFsMax {
			t.Fatalf("96G Blackwell MIG option %+v exceeds VFsMax (%d)", opt, devices.VFsMax)
		}
		if opt.ProfileSizeMiB == 2*1024 {
			t.Fatalf("96G Blackwell MIG option %+v should omit 2G profile (exceeds VFsMax=%d)", opt, devices.VFsMax)
		}
	}
}

func TestScaleVGPUConfigXML_BlackwellMIG16G_Real620XML(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real 620.70.04 vgpuConfig.xml verification")
	}
	xmlPath := filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "vgpuConfig.xml")
	data, err := os.ReadFile(xmlPath)
	if err != nil {
		t.Skipf("stock 620.70.04 XML not present: %v", err)
	}

	pf16, _ := devices.ParsePF("0000:04:00.0")
	pf32, _ := devices.ParsePF("0000:05:00.0")
	card16 := CardInfo{BDF: pf16, Device: devices.Entry(0x2d04), FBTotalMiB: 16311}
	card32 := CardInfo{BDF: pf32, Device: devices.Entry(0x2b85), FBTotalMiB: 32607}

	// Single 16G GB206 against real 620.70.04 vgpuConfig.xml.
	res, err := ScaleVGPUConfigXML(data, []CardInfo{card16})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(620, 16G): %v", err)
	}
	assertWellFormedXML(t, res.XML)
	assertNoDuplicateVgpuTypeIDs(t, res.XML)
	assertValidBlackwellMIGSection(t, res.XML, card16, res.CardMIGOptions[pf16],
		[]int{2, 4, 8, 16},
		[]int{2, 4, 8},
		[]int{2, 4},
	)
	if def := DefaultTypeFor(card16, 4, res.CardOptions[pf16]); def != 1521 {
		t.Fatalf("16G GB206 DefaultTypeFor(4) = %d, want 1521 (DC-4Q)", def)
	}
	rtNonMIG, err := ParseScaledCardOptions(res.XML, card16)
	if err != nil {
		t.Fatalf("ParseScaledCardOptions: %v", err)
	}
	if !reflect.DeepEqual(rtNonMIG, res.CardOptions[pf16]) {
		t.Fatalf("ParseScaledCardOptions mismatch on 620 16G XML")
	}

	// Verify exact deterministic FULL+gfx IDs on single 16G GB206 (all unused stock 0x2BB5 RM IDs).
	var fullIDs []int
	for _, opt := range res.CardMIGOptions[pf16] {
		if opt.PartitionFlag == 0x20 {
			fullIDs = append(fullIDs, opt.ID)
		}
	}
	wantFullIDs := []int{1578, 1581, 1584, 1587}
	if !reflect.DeepEqual(fullIDs, wantFullIDs) {
		t.Fatalf("16G GB206 FULL+gfx IDs = %v, want %v", fullIDs, wantFullIDs)
	}

	// Multi-card 16G + 32G Blackwell against real 620.70.04 XML: zero collisions, zero duplicates.
	resMix, err := ScaleVGPUConfigXML(data, []CardInfo{card16, card32})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(620, 16G+32G): %v", err)
	}
	assertWellFormedXML(t, resMix.XML)
	assertNoDuplicateVgpuTypeIDs(t, resMix.XML)
	assertValidBlackwellMIGSection(t, resMix.XML, card16, resMix.CardMIGOptions[pf16],
		[]int{2, 4, 8, 16},
		[]int{2, 4, 8},
		[]int{2, 4},
	)
	assertValidBlackwellMIGSection(t, resMix.XML, card32, resMix.CardMIGOptions[pf32],
		[]int{2, 4, 8, 12, 16, 32},
		[]int{2, 4, 8, 16},
		[]int{2, 4, 8},
	)
	seen := make(map[int]bool)
	for _, opt := range resMix.CardMIGOptions[pf16] {
		seen[opt.ID] = true
	}
	for _, opt := range resMix.CardMIGOptions[pf32] {
		if seen[opt.ID] {
			t.Fatalf("620 mixed 16G+32G collided on MIG vgpuTypeId=%d", opt.ID)
		}
	}

	// 4-card mixed-VRAM Blackwell (8G+12G+16G+32G) exercises in-place stock <vgpuType>
	// replacement once unused RM IDs are exhausted: verify zero duplicate <vgpuType id>s
	// and unique maxInstancePerGI==1 anchor per emitted tier on every card.
	pf8, _ := devices.ParsePF("0000:06:00.0")
	pf12, _ := devices.ParsePF("0000:07:00.0")
	cards4 := []CardInfo{
		{BDF: pf8, Device: devices.Entry(0x2d05), FBTotalMiB: 8151},
		{BDF: pf12, Device: devices.Entry(0x2d04), FBTotalMiB: 12227},
		card16,
		card32,
	}
	res4, err := ScaleVGPUConfigXML(data, cards4)
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML(620, 4-card): %v", err)
	}
	assertWellFormedXML(t, res4.XML)
	assertNoDuplicateVgpuTypeIDs(t, res4.XML)
	globalSeen := make(map[int]devices.BDF)
	for _, c := range cards4 {
		mOpts := res4.CardMIGOptions[c.BDF]
		if len(mOpts) == 0 {
			t.Fatalf("4-card %s emitted 0 MIG options", c.BDF)
		}
		for _, opt := range mOpts {
			if prev, dup := globalSeen[opt.ID]; dup {
				t.Fatalf("4-card %s and %s collided on MIG vgpuTypeId=%d", prev, c.BDF, opt.ID)
			}
			globalSeen[opt.ID] = c.BDF
		}
	}
}
