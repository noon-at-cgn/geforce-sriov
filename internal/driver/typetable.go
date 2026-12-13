// SPDX-License-Identifier: MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.

package driver

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// VGPUProfile holds memory sizing metadata parsed from a <vgpuType> entry in
// NVIDIA's vgpuConfig.xml. All sizes are in MiB.
type VGPUProfile struct {
	ID               int
	Name             string
	ProfileSizeMiB   int
	FramebufferMiB   int
	FBReservationMiB int
	GSPHeapMiB       int
	GPUInstanceSize  int
	MaxInstancePerGI int
	IsQType          bool
}

// VGPUOption represents one offered vGPU type in a card's scaled type table.
type VGPUOption struct {
	ID               int
	Name             string
	ProfileSizeMiB   int
	FramebufferMiB   int
	FBReservationMiB int
	GSPHeapMiB       int
	Instances        int
	IsQType          bool
}

// VGPUMIGOption represents one scaled Blackwell Universal MIG vGPU type
// offered in a card's scaled type table.
type VGPUMIGOption struct {
	ID               int
	Name             string
	PartitionFlag    uint32 // 0x20 (FULL+gfx), 0x45 (HALF+gfx), 0x8e (QUARTER+gfx)
	GPUInstanceSize  int    // 4 (FULL), 2 (HALF), 1 (QUARTER)
	GIMemoryGiB      int
	ProfileSizeMiB   int
	FramebufferMiB   int
	FBReservationMiB int
	GSPHeapMiB       int
	MaxInstancePerGI int
	MaxVgpus         int
}

// ScaledSection describes one generated <pgpu> memory-class section (D171/D183).
type ScaledSection struct {
	Generation     devices.Generation
	TargetDevice   uint16
	SourceSubsys   uint16
	Subsystem      uint16
	LimitMiB       int
	NominalGiB     int
	Representative devices.BDF
	Kept           int // count of original <supportedVgpu> entries kept from source <pgpu>
	Dropped        int // count of original <supportedVgpu> entries dropped from source <pgpu>
	AnchorTypeID   int // inserted exact-GiB 1:1 anchor vGPU type ID (0 if source already had one)
	AnchorTier     int // 0 = none needed, 1 = reused stock same-gen anchor (804/805/1035), 2 = synthesized anchor
	Options        []VGPUOption
	MIGOptions     []VGPUMIGOption
}

// ScaledXMLResult is the pure in-memory result of ScaleVGPUConfigXML.
type ScaledXMLResult struct {
	XML            []byte
	Sections       []ScaledSection
	CardSubsystems map[devices.BDF]uint16
	CardMemoryGiB  map[devices.BDF]int
	CardOptions    map[devices.BDF][]VGPUOption
	CardMIGOptions map[devices.BDF][]VGPUMIGOption
}

// TypeTableResult is returned by GenerateTypeTable after writing artifacts.
type TypeTableResult struct {
	Scaled  *ScaledXMLResult
	XMLPath string
	EnvPath string
	RecPath string
	Changed bool
}

// NominalMemGiB rounds fbTotalMiB up to whole GiB (matching gs_card_mem_mib/1024).
func NominalMemGiB(fbTotalMiB int) int {
	if fbTotalMiB <= 0 {
		return 0
	}
	return (fbTotalMiB + 1023) / 1024
}

// NominalMemMiB rounds fbTotalMiB up to a whole GiB multiple in MiB (gs_card_mem_mib).
func NominalMemMiB(fbTotalMiB int) int {
	return NominalMemGiB(fbTotalMiB) * 1024
}

// PresentedSubsystem computes the D171 presented PCI subsystem ID (0x1000 + GiB)
// for a card reporting fbTotalMiB MiB of memory.total. Returns 0 if fbTotalMiB <= 0.
func PresentedSubsystem(fbTotalMiB int) uint16 {
	if fbTotalMiB <= 0 {
		return 0
	}
	return uint16(devices.PresentedSubBase + NominalMemGiB(fbTotalMiB))
}

// FitCount computes the D183 scaled instance count for profile on a card with
// fbTotalMiB MiB of framebuffer:
//
//	n = floor(nominalMiB / max(profileSize, framebuffer + fbReservation + gspHeapSize))
//
// Clamped to devices.VFsMax (32).
func FitCount(p VGPUProfile, fbTotalMiB int) int {
	if fbTotalMiB <= 0 {
		return 0
	}
	slot := p.FramebufferMiB + p.FBReservationMiB + p.GSPHeapMiB
	if slot < p.ProfileSizeMiB {
		slot = p.ProfileSizeMiB
	}
	if slot <= 0 {
		return 0
	}
	n := NominalMemMiB(fbTotalMiB) / slot
	if n > devices.VFsMax {
		n = devices.VFsMax
	}
	return n
}

// IsQTypeName reports whether a vGPU type name is a non-MIG Q-series profile
// (e.g. "NVIDIA RTX6000Ada-2Q", excluding MIG profiles like "DC-1-2Q").
func IsQTypeName(name string) bool {
	if len(name) < 2 || name[len(name)-1] != 'Q' {
		return false
	}
	prev := name[len(name)-2]
	if prev < '0' || prev > '9' {
		return false
	}
	lastDash := strings.LastIndexByte(name, '-')
	if lastDash <= 0 {
		return true
	}
	before := name[:lastDash]
	prevDash := strings.LastIndexByte(before, '-')
	seg := before
	if prevDash >= 0 {
		seg = before[prevDash+1:]
	}
	if seg == "" {
		return true
	}
	// If the segment immediately before "-<N>Q" is all digits (e.g. "-1-2Q"), it is MIG.
	allDigits := true
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}

// DefaultTypeFor selects the default vGPU type ID for card (D167):
// largest Q-series type with scaled count >= vfCount (first on size tie),
// else smallest Q-series type with count >= 1, else 0.
func DefaultTypeFor(card CardInfo, vfCount int, table []VGPUOption) int {
	want := vfCount
	if want < 1 {
		want = devices.DefaultVFs
	}
	if want > devices.VFsMax {
		want = devices.VFsMax
	}
	nominal := NominalMemMiB(card.FBTotalMiB)

	var bestAll *VGPUOption
	var smallest *VGPUOption
	for i := range table {
		opt := &table[i]
		if !opt.IsQType || opt.ProfileSizeMiB <= 0 {
			continue
		}
		if nominal > 0 && opt.ProfileSizeMiB > nominal {
			continue
		}
		inst := opt.Instances
		if nominal > 0 && nominal/opt.ProfileSizeMiB < inst {
			inst = nominal / opt.ProfileSizeMiB
		}
		if inst < 1 {
			continue
		}
		if inst >= want && (bestAll == nil || opt.ProfileSizeMiB > bestAll.ProfileSizeMiB) {
			bestAll = opt
		}
		if smallest == nil || opt.ProfileSizeMiB < smallest.ProfileSizeMiB {
			smallest = opt
		}
	}
	if bestAll != nil {
		return bestAll.ID
	}
	if smallest != nil {
		return smallest.ID
	}
	return 0
}

// ParseVGPUProfiles parses all <vgpuType> definitions from vgpuConfig.xml using
// Go's stdlib encoding/xml.
func ParseVGPUProfiles(xmlData []byte) (map[int]VGPUProfile, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	profiles := make(map[int]VGPUProfile)

	var inType bool
	var cur VGPUProfile
	var curChild string
	var textBuf strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse vgpuConfig.xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "vgpuType" {
				inType = true
				cur = VGPUProfile{}
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "id":
						id, err := strconv.Atoi(strings.TrimSpace(a.Value))
						if err == nil {
							cur.ID = id
						}
					case "name":
						cur.Name = a.Value
						cur.IsQType = IsQTypeName(a.Value)
					}
				}
			} else if inType {
				curChild = t.Name.Local
				textBuf.Reset()
			}
		case xml.CharData:
			if inType && curChild != "" {
				textBuf.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "vgpuType" && inType {
				if cur.ID > 0 {
					profiles[cur.ID] = cur
				}
				inType = false
				curChild = ""
			} else if inType && t.Name.Local == curChild {
				val := strings.TrimSpace(textBuf.String())
				switch curChild {
				case "profileSize":
					cur.ProfileSizeMiB = parseXMLBytesToMiB(val)
				case "framebuffer":
					cur.FramebufferMiB = parseXMLBytesToMiB(val)
				case "fbReservation":
					cur.FBReservationMiB = parseXMLBytesToMiB(val)
				case "gspHeapSize":
					cur.GSPHeapMiB = parseXMLBytesToMiB(val)
				case "gpuInstanceSize":
					cur.GPUInstanceSize = parseXMLInt(val)
				case "maxInstancePerGI":
					cur.MaxInstancePerGI = parseXMLInt(val)
				}
				curChild = ""
			}
		}
	}
	return profiles, nil
}

func parseXMLBytesToMiB(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0
	}
	return int(v >> 20)
}

func parseXMLInt(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(s, 0, 64)
	if err != nil {
		return 0
	}
	return int(v)
}

func parseXMLAttrUint16(attrs []xml.Attr, name string) (uint16, bool) {
	for _, a := range attrs {
		if a.Name.Local == name {
			v, err := strconv.ParseUint(strings.TrimSpace(a.Value), 0, 32)
			if err != nil || v > 0xffff {
				return 0, false
			}
			return uint16(v), true
		}
	}
	return 0, false
}

func parseXMLAttrInt(attrs []xml.Attr, name string) (int, bool) {
	for _, a := range attrs {
		if a.Name.Local == name {
			v, err := strconv.Atoi(strings.TrimSpace(a.Value))
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// stockAnchorSpec maps an odd-VRAM (generation, nominalGiB) pair to a native
// stock same-generation 1:1 anchor <vgpuType> present in both R580 & R620 XMLs.
type stockAnchorSpec struct {
	Gen        devices.Generation
	NominalGiB int
	VGPUID     int
	SourceDev  uint16
}

var tier1StockAnchors = []stockAnchorSpec{
	{Gen: devices.GenAmpere, NominalGiB: 10, VGPUID: 804, SourceDev: 0x2238}, // NVIDIA A10M-10Q
	{Gen: devices.GenAmpere, NominalGiB: 20, VGPUID: 805, SourceDev: 0x2238}, // NVIDIA A10M-20Q
	{Gen: devices.GenAda, NominalGiB: 32, VGPUID: 1035, SourceDev: 0x26B2},   // NVIDIA RTX5000-Ada-32Q
}

type pgpuKey struct {
	devID    uint16
	subsysID uint16
}

type anchorResources struct {
	hasVgpuTypesWrapper bool
	vgpuTypeTokens      map[int][]xml.Token
	tier1Supported      map[int][]xml.Token
	sourcePGPUs         map[pgpuKey][]xml.Token
}

func findTier1Anchor(gen devices.Generation, nominalGiB int) (stockAnchorSpec, bool) {
	for _, spec := range tier1StockAnchors {
		if spec.Gen == gen && spec.NominalGiB == nominalGiB {
			return spec, true
		}
	}
	return stockAnchorSpec{}, false
}

// syntheticAnchorID returns a deterministic unused vGPU type ID for a Tier-2
// synthesized exact-GiB 1:1 anchor: 9000 + genIndex*100 + nominalGiB for
// nominalGiB < 100 (e.g. 9032 Ampere 32G, 9120 Ada 20G, 9264 Blackwell 64G),
// or 10000 + genIndex*1000 + nominalGiB for >= 100 GiB.
func syntheticAnchorID(gen devices.Generation, nominalGiB int, used map[int]bool) int {
	genIndex := 0
	switch gen {
	case devices.GenAmpere:
		genIndex = 0
	case devices.GenAda:
		genIndex = 1
	case devices.GenBlackwell:
		genIndex = 2
	}
	id := 9000 + genIndex*100 + nominalGiB
	if nominalGiB >= 100 {
		id = 10000 + genIndex*1000 + nominalGiB
	}
	for used[id] {
		id++
	}
	return id
}

func synthAnchorName(templateName string, nominalGiB int) string {
	if lastDash := strings.LastIndexByte(templateName, '-'); lastDash >= 0 {
		return fmt.Sprintf("%s%dQ", templateName[:lastDash+1], nominalGiB)
	}
	if templateName == "" {
		return fmt.Sprintf("NVIDIA-vGPU-%dQ", nominalGiB)
	}
	return fmt.Sprintf("%s-%dQ", templateName, nominalGiB)
}

func collectAnchorResources(xmlData []byte, wantedPGPUs map[pgpuKey]bool) (*anchorResources, error) {
	res := &anchorResources{
		vgpuTypeTokens: make(map[int][]xml.Token),
		tier1Supported: make(map[int][]xml.Token),
		sourcePGPUs:    make(map[pgpuKey][]xml.Token),
	}
	tier1ByDev := make(map[uint16]map[int]bool)
	for _, spec := range tier1StockAnchors {
		if tier1ByDev[spec.SourceDev] == nil {
			tier1ByDev[spec.SourceDev] = make(map[int]bool)
		}
		tier1ByDev[spec.SourceDev][spec.VGPUID] = true
	}

	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("scan vgpuConfig.xml: %w", err)
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart {
			continue
		}
		switch se.Name.Local {
		case "vgpuTypes":
			res.hasVgpuTypesWrapper = true
		case "vgpuType":
			id, ok := parseXMLAttrInt(se.Attr, "id")
			subToks, err := readGenericSubtreeTokens(dec, se)
			if err != nil {
				return nil, err
			}
			if ok && id > 0 {
				res.vgpuTypeTokens[id] = subToks
			}
		case "pgpu":
			pgpuToks, devID, subsysID, err := readSubtreeTokens(dec, se)
			if err != nil {
				return nil, err
			}
			key := pgpuKey{devID: devID, subsysID: subsysID}
			if wantedPGPUs[key] {
				if _, exists := res.sourcePGPUs[key]; !exists {
					res.sourcePGPUs[key] = pgpuToks
				}
			}
			if wantIDs := tier1ByDev[devID]; len(wantIDs) > 0 {
				extractSupportedVgpuTokens(pgpuToks, wantIDs, res.tier1Supported)
			}
		}
	}
	return res, nil
}

func readGenericSubtreeTokens(dec *xml.Decoder, start xml.StartElement) ([]xml.Token, error) {
	tokens := []xml.Token{start.Copy()}
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("unclosed <%s> element in vgpuConfig.xml: %w", start.Name.Local, err)
		}
		cp := xml.CopyToken(tok)
		tokens = append(tokens, cp)
		switch cp.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return tokens, nil
}

func extractSupportedVgpuTokens(pgpuTokens []xml.Token, wantIDs map[int]bool, out map[int][]xml.Token) {
	for i := 0; i < len(pgpuTokens); i++ {
		se, ok := pgpuTokens[i].(xml.StartElement)
		if !ok || se.Name.Local != "supportedVgpu" {
			continue
		}
		vgpuID, ok := parseXMLAttrInt(se.Attr, "vgpuId")
		if !ok {
			continue
		}
		subStart := i
		depth := 1
		i++
		for i < len(pgpuTokens) && depth > 0 {
			switch pgpuTokens[i].(type) {
			case xml.StartElement:
				depth++
			case xml.EndElement:
				depth--
			}
			i++
		}
		subEnd := i
		i-- // compensate for loop increment
		if wantIDs[vgpuID] {
			if _, exists := out[vgpuID]; !exists {
				cp := make([]xml.Token, subEnd-subStart)
				for k := range cp {
					cp[k] = xml.CopyToken(pgpuTokens[subStart+k])
				}
				out[vgpuID] = cp
			}
		}
	}
}

// ScaleVGPUConfigXML scales NVIDIA's vgpuConfig.xml for cards using D171
// (one <pgpu> per unique generation + nominal GiB with subsystemId 0x1000+GiB),
// D183 (count = floor(nominal / max(profileSize, fb + fbRes + gspHeap)),
// dropping count 0, preserving order and all <vgpuType> definitions), and
// Gap 2 exact-GiB 1:1 anchor insertion (Tier-1 stock reuse of 804/805/1035,
// Tier-2 synthesized fallback) so odd-VRAM and VRAM-modded GPUs get full
// placementRegionSize == nominalGiB without losing 2-16 GiB or overlapping slots.
func ScaleVGPUConfigXML(xmlData []byte, cards []CardInfo) (*ScaledXMLResult, error) {
	if len(cards) == 0 {
		return nil, fmt.Errorf("no selected cards provided for type table scaling")
	}
	profiles, err := ParseVGPUProfiles(xmlData)
	if err != nil {
		return nil, err
	}

	// Build unique (generation, nominalGiB) sections in generation order then card order.
	var sections []ScaledSection
	cardSubsys := make(map[devices.BDF]uint16, len(cards))
	cardMemGiB := make(map[devices.BDF]int, len(cards))
	wantedPGPUs := make(map[pgpuKey]bool)

	findSection := func(devID, subsys uint16) int {
		for i := range sections {
			if sections[i].TargetDevice == devID && sections[i].Subsystem == subsys {
				return i
			}
		}
		return -1
	}

	for _, gen := range []devices.Generation{devices.GenAmpere, devices.GenAda, devices.GenBlackwell} {
		target := gen.Target()
		for _, c := range cards {
			if c.Device.Generation != gen {
				continue
			}
			if c.FBTotalMiB <= 0 {
				return nil, fmt.Errorf("memory of %s cannot be read (fb_total_mib=0)", c.BDF)
			}
			sub := PresentedSubsystem(c.FBTotalMiB)
			cardSubsys[c.BDF] = sub
			cardMemGiB[c.BDF] = NominalMemGiB(c.FBTotalMiB)
			if findSection(target.Device, sub) >= 0 {
				continue
			}
			sections = append(sections, ScaledSection{
				Generation:     gen,
				TargetDevice:   target.Device,
				SourceSubsys:   target.Subsystem,
				Subsystem:      sub,
				LimitMiB:       c.FBTotalMiB,
				NominalGiB:     NominalMemGiB(c.FBTotalMiB),
				Representative: c.BDF,
			})
			wantedPGPUs[pgpuKey{devID: target.Device, subsysID: target.Subsystem}] = true
		}
	}
	if len(sections) == 0 {
		return nil, fmt.Errorf("no supported cards to scale in vgpuConfig.xml")
	}

	anchorRes, err := collectAnchorResources(xmlData, wantedPGPUs)
	if err != nil {
		return nil, err
	}

	// Track all existing + synthesized vGPU type IDs to avoid collisions.
	usedTypeIDs := make(map[int]bool, len(profiles)+len(sections))
	for id := range profiles {
		usedTypeIDs[id] = true
	}

	// Pre-rewrite every matched section so any synthesized/replaced <vgpuType>
	// definitions are ready before the first <pgpu> is emitted.
	rewrittenSections := make([][]xml.Token, len(sections))
	var synthVgpuTypeTokens [][]xml.Token
	replacedVgpuTypes := make(map[int][]xml.Token)
	canScaleBWMIG := hasBlackwellMIGTemplates(profiles, anchorRes)
	for idx := range sections {
		sec := &sections[idx]
		srcPGPU, ok := anchorRes.sourcePGPUs[pgpuKey{devID: sec.TargetDevice, subsysID: sec.SourceSubsys}]
		if !ok {
			return nil, fmt.Errorf("vgpuConfig.xml has no <pgpu> section 0x%04X/0x%X for %s",
				sec.TargetDevice, sec.SourceSubsys, sec.Representative)
		}
		dropStockMIG := sec.Generation == devices.GenBlackwell && canScaleBWMIG
		rewritten, synthToks, err := rewritePGPUSection(srcPGPU, sec, profiles, anchorRes, usedTypeIDs, dropStockMIG)
		if err != nil {
			return nil, err
		}
		rewrittenSections[idx] = rewritten
		if len(synthToks) > 0 {
			synthVgpuTypeTokens = append(synthVgpuTypeTokens, synthToks)
		}
	}

	if canScaleBWMIG {
		migSynth, migReplaced := applyBlackwellMIGScaling(sections, rewrittenSections, profiles, anchorRes, usedTypeIDs)
		synthVgpuTypeTokens = append(synthVgpuTypeTokens, migSynth...)
		for id, toks := range migReplaced {
			replacedVgpuTypes[id] = toks
		}
	}

	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	var out bytes.Buffer
	enc := xml.NewEncoder(&out)
	emittedSynth := len(synthVgpuTypeTokens) == 0

	emitSynthTypes := func() error {
		if emittedSynth {
			return nil
		}
		for _, toks := range synthVgpuTypeTokens {
			if err := enc.EncodeToken(xml.CharData("\n  ")); err != nil {
				return err
			}
			for _, t := range toks {
				if err := enc.EncodeToken(t); err != nil {
					return err
				}
			}
		}
		if err := enc.EncodeToken(xml.CharData("\n  ")); err != nil {
			return err
		}
		emittedSynth = true
		return nil
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode vgpuConfig.xml: %w", err)
		}

		if ee, isEnd := tok.(xml.EndElement); isEnd && ee.Name.Local == "vgpuTypes" && anchorRes.hasVgpuTypesWrapper {
			if err := emitSynthTypes(); err != nil {
				return nil, fmt.Errorf("encode synthesized vgpuType: %w", err)
			}
			if err := enc.EncodeToken(tok); err != nil {
				return nil, fmt.Errorf("encode vgpuConfig.xml token: %w", err)
			}
			continue
		}

		se, isStart := tok.(xml.StartElement)
		if isStart && se.Name.Local == "vgpuType" && len(replacedVgpuTypes) > 0 {
			if id, ok := parseXMLAttrInt(se.Attr, "id"); ok {
				if repl, hasRepl := replacedVgpuTypes[id]; hasRepl {
					if _, err := readGenericSubtreeTokens(dec, se); err != nil {
						return nil, err
					}
					for _, rt := range repl {
						if err := enc.EncodeToken(rt); err != nil {
							return nil, fmt.Errorf("encode replaced vgpuType %d: %w", id, err)
						}
					}
					continue
				}
			}
		}
		if !isStart || se.Name.Local != "pgpu" {
			if err := enc.EncodeToken(tok); err != nil {
				return nil, fmt.Errorf("encode vgpuConfig.xml token: %w", err)
			}
			continue
		}

		if !anchorRes.hasVgpuTypesWrapper {
			if err := emitSynthTypes(); err != nil {
				return nil, fmt.Errorf("encode synthesized vgpuType: %w", err)
			}
		}

		// Buffer the entire <pgpu>...</pgpu> subtree.
		pgpuTokens, devID, subsysID, err := readSubtreeTokens(dec, se)
		if err != nil {
			return nil, err
		}

		var matching []int
		for idx := range sections {
			if sections[idx].TargetDevice == devID && sections[idx].SourceSubsys == subsysID {
				matching = append(matching, idx)
			}
		}

		if len(matching) == 0 {
			for _, t := range pgpuTokens {
				if err := enc.EncodeToken(t); err != nil {
					return nil, fmt.Errorf("encode unmodified pgpu: %w", err)
				}
			}
			continue
		}

		for _, idx := range matching {
			for _, t := range rewrittenSections[idx] {
				if err := enc.EncodeToken(t); err != nil {
					return nil, fmt.Errorf("encode scaled pgpu 0x%04X/0x%04X: %w", sections[idx].TargetDevice, sections[idx].Subsystem, err)
				}
			}
		}
	}

	if err := enc.Flush(); err != nil {
		return nil, fmt.Errorf("flush scaled vgpuConfig.xml: %w", err)
	}

	cardOpts := make(map[devices.BDF][]VGPUOption, len(cards))
	cardMIGOpts := make(map[devices.BDF][]VGPUMIGOption, len(cards))
	for _, c := range cards {
		target := c.Device.Generation.Target()
		sub := cardSubsys[c.BDF]
		if idx := findSection(target.Device, sub); idx >= 0 {
			opts := make([]VGPUOption, len(sections[idx].Options))
			copy(opts, sections[idx].Options)
			cardOpts[c.BDF] = opts
			if len(sections[idx].MIGOptions) > 0 {
				mOpts := make([]VGPUMIGOption, len(sections[idx].MIGOptions))
				copy(mOpts, sections[idx].MIGOptions)
				cardMIGOpts[c.BDF] = mOpts
			}
		}
	}

	return &ScaledXMLResult{
		XML:            out.Bytes(),
		Sections:       sections,
		CardSubsystems: cardSubsys,
		CardMemoryGiB:  cardMemGiB,
		CardOptions:    cardOpts,
		CardMIGOptions: cardMIGOpts,
	}, nil
}

func readSubtreeTokens(dec *xml.Decoder, start xml.StartElement) (tokens []xml.Token, devID, subsysID uint16, err error) {
	tokens = append(tokens, start.Copy())
	depth := 1
	devID = 0xffff
	subsysID = 0xffff
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return nil, 0, 0, fmt.Errorf("unclosed <pgpu> element in vgpuConfig.xml: %w", err)
		}
		cp := xml.CopyToken(tok)
		tokens = append(tokens, cp)
		switch t := cp.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "devId" {
				if d, ok := parseXMLAttrUint16(t.Attr, "deviceId"); ok {
					devID = d
				}
				if s, ok := parseXMLAttrUint16(t.Attr, "subsystemId"); ok {
					subsysID = s
				}
			}
		case xml.EndElement:
			depth--
		}
	}
	return tokens, devID, subsysID, nil
}

func rewritePGPUSection(
	pgpuTokens []xml.Token,
	sec *ScaledSection,
	profiles map[int]VGPUProfile,
	anchorRes *anchorResources,
	usedTypeIDs map[int]bool,
	dropStockMIG bool,
) ([]xml.Token, []xml.Token, error) {
	var out []xml.Token
	usableMiB := NominalMemMiB(sec.LimitMiB)
	largestMiB := 0
	largestCount := 0
	largest1to1ProfileMiB := 0

	// Track largest fitting non-MIG Q-type (and fallback any-type) for Tier-2 anchor synthesis.
	var (
		tmplQID       int
		tmplQSizeMiB  int
		tmplQSubToks  []xml.Token
		tmplAnyID     int
		tmplAnySize   int
		tmplAnySubTok []xml.Token
	)

	// Pre-scan surviving <supportedVgpu> entries so orphaned MIG profiles
	// (gpuInstanceSize != 0 whose (id & 3) group lost its maxInstancePerGI == 1
	// anchor after VRAM filtering) are dropped cleanly.
	var migGroupAnchor [4]bool
	for j := 0; j < len(pgpuTokens); j++ {
		se, ok := pgpuTokens[j].(xml.StartElement)
		if !ok || se.Name.Local != "supportedVgpu" {
			continue
		}
		vgpuID, ok := parseXMLAttrInt(se.Attr, "vgpuId")
		if !ok {
			continue
		}
		prof, hasProf := profiles[vgpuID]
		if !hasProf || prof.ProfileSizeMiB <= 0 {
			continue
		}
		if FitCount(prof, sec.LimitMiB) == 0 || prof.ProfileSizeMiB > usableMiB {
			continue
		}
		if prof.MaxInstancePerGI == 1 {
			migGroupAnchor[vgpuID&3] = true
		}
	}

	i := 0
	for i < len(pgpuTokens) {
		tok := pgpuTokens[i]
		se, isStart := tok.(xml.StartElement)
		if !isStart {
			out = append(out, xml.CopyToken(tok))
			i++
			continue
		}

		// Rewrite subsystemId on <devId>.
		if se.Name.Local == "devId" {
			cp := se.Copy()
			replaced := false
			for ai := range cp.Attr {
				if cp.Attr[ai].Name.Local == "subsystemId" {
					cp.Attr[ai].Value = fmt.Sprintf("0x%04X", sec.Subsystem)
					replaced = true
				}
			}
			if !replaced {
				cp.Attr = append(cp.Attr, xml.Attr{
					Name:  xml.Name{Local: "subsystemId"},
					Value: fmt.Sprintf("0x%04X", sec.Subsystem),
				})
			}
			out = append(out, cp)
			i++
			continue
		}

		// Scale or drop each <supportedVgpu vgpuId="...">...</supportedVgpu>.
		if se.Name.Local == "supportedVgpu" {
			vgpuID, ok := parseXMLAttrInt(se.Attr, "vgpuId")
			if !ok {
				return nil, nil, fmt.Errorf("section 0x%04X/0x%X has <supportedVgpu> without integer vgpuId", sec.TargetDevice, sec.SourceSubsys)
			}

			// Collect tokens for this <supportedVgpu> subtree.
			subStart := i
			depth := 1
			i++
			for i < len(pgpuTokens) && depth > 0 {
				switch pgpuTokens[i].(type) {
				case xml.StartElement:
					depth++
				case xml.EndElement:
					depth--
				}
				i++
			}
			subTokens := pgpuTokens[subStart:i]

			prof, hasProf := profiles[vgpuID]
			if !hasProf || prof.ProfileSizeMiB <= 0 {
				return nil, nil, fmt.Errorf("type %d in section 0x%04X/0x%X has no readable <profileSize>", vgpuID, sec.TargetDevice, sec.SourceSubsys)
			}

			count := FitCount(prof, sec.LimitMiB)
			if count == 0 || prof.ProfileSizeMiB > usableMiB {
				sec.Dropped++
				continue
			}
			if prof.GPUInstanceSize != 0 && (dropStockMIG || !migGroupAnchor[vgpuID&3]) {
				sec.Dropped++
				continue
			}

			scaledSub, hasMaxVgpus := rewriteMaxVgpus(subTokens, count)
			if !hasMaxVgpus {
				return nil, nil, fmt.Errorf("type %d in section 0x%04X/0x%X has no <maxVgpus>", vgpuID, sec.TargetDevice, sec.SourceSubsys)
			}
			out = append(out, scaledSub...)
			sec.Kept++
			if prof.GPUInstanceSize == 0 {
				sec.Options = append(sec.Options, VGPUOption{
					ID:               vgpuID,
					Name:             prof.Name,
					ProfileSizeMiB:   prof.ProfileSizeMiB,
					FramebufferMiB:   prof.FramebufferMiB,
					FBReservationMiB: prof.FBReservationMiB,
					GSPHeapMiB:       prof.GSPHeapMiB,
					Instances:        count,
					IsQType:          prof.IsQType,
				})
			}
			if prof.ProfileSizeMiB > largestMiB {
				largestMiB = prof.ProfileSizeMiB
				largestCount = count
			}
			if count == 1 && prof.GPUInstanceSize == 0 && prof.ProfileSizeMiB > largest1to1ProfileMiB {
				largest1to1ProfileMiB = prof.ProfileSizeMiB
			}
			if prof.IsQType && prof.GPUInstanceSize == 0 && prof.ProfileSizeMiB >= tmplQSizeMiB {
				tmplQID = vgpuID
				tmplQSizeMiB = prof.ProfileSizeMiB
				tmplQSubToks = subTokens
			}
			if prof.GPUInstanceSize == 0 && prof.ProfileSizeMiB >= tmplAnySize {
				tmplAnyID = vgpuID
				tmplAnySize = prof.ProfileSizeMiB
				tmplAnySubTok = subTokens
			}
			continue
		}

		out = append(out, xml.CopyToken(tok))
		i++
	}

	if sec.Kept == 0 || largestCount < 1 {
		return nil, nil, fmt.Errorf("%s: no vGPU type in section 0x%04X/0x%X fits %d MiB",
			sec.Representative, sec.TargetDevice, sec.SourceSubsys, usableMiB)
	}

	// Gap 2 exact-GiB 1:1 anchor insertion: when no surviving maxInstance==1
	// profile matches sec.NominalGiB (e.g. 10G/20G Ampere, 32G Ada, 20G Ada,
	// 64G Blackwell), RM's vgpuMgrSetNominalFbSize would shrink placementRegionSize
	// to the next smaller profile, losing 2-16 GiB or causing slot overlaps.
	var synthVgpuType []xml.Token
	if largest1to1ProfileMiB < sec.NominalGiB*1024 && anchorRes != nil {
		// Tier 1: reuse stock same-generation exact-GiB anchor (804/805/1035).
		inserted := false
		if spec, ok := findTier1Anchor(sec.Generation, sec.NominalGiB); ok {
			prof, hasProf := profiles[spec.VGPUID]
			srcSub, hasSub := anchorRes.tier1Supported[spec.VGPUID]
			if hasProf && hasSub && prof.ProfileSizeMiB == sec.NominalGiB*1024 {
				if anchorSub, hasMax := rewriteMaxVgpus(srcSub, 1); hasMax {
					out = insertBeforePGPUEnd(out, anchorSub)
					sec.Options = append(sec.Options, VGPUOption{
						ID:               spec.VGPUID,
						Name:             prof.Name,
						ProfileSizeMiB:   prof.ProfileSizeMiB,
						FramebufferMiB:   prof.FramebufferMiB,
						FBReservationMiB: prof.FBReservationMiB,
						GSPHeapMiB:       prof.GSPHeapMiB,
						Instances:        1,
						IsQType:          prof.IsQType,
					})
					sec.AnchorTypeID = spec.VGPUID
					sec.AnchorTier = 1
					inserted = true
				}
			}
		}

		// Tier 2: synthesize deterministic exact-GiB anchor cloned from the
		// section's largest fitting Q-type (preserving its valid same-gen <devId>
		// and template <digest>).
		if !inserted {
			tmplID := tmplQID
			tmplSub := tmplQSubToks
			if tmplID == 0 {
				tmplID = tmplAnyID
				tmplSub = tmplAnySubTok
			}
			if tmplID > 0 && len(tmplSub) > 0 {
				if tmplTypeToks, ok := anchorRes.vgpuTypeTokens[tmplID]; ok {
					tmplProf := profiles[tmplID]
					synthID := syntheticAnchorID(sec.Generation, sec.NominalGiB, usedTypeIDs)
					usedTypeIDs[synthID] = true
					synthName := synthAnchorName(tmplProf.Name, sec.NominalGiB)

					rawFbMiB := sec.NominalGiB*1024 - tmplProf.FBReservationMiB - tmplProf.GSPHeapMiB
					fbMiB := (rawFbMiB / 64) * 64
					if fbMiB <= 0 {
						fbMiB = ((sec.NominalGiB * 1024 * 7 / 8) / 64) * 64
						if fbMiB <= 0 {
							fbMiB = sec.NominalGiB * 1024
						}
					}

					synthVgpuType = cloneSynthesizedVgpuType(tmplTypeToks, synthID, synthName, sec.NominalGiB, fbMiB)
					anchorSub, hasMax := rewriteSupportedVgpuForSynth(tmplSub, synthID, 1)
					if hasMax {
						out = insertBeforePGPUEnd(out, anchorSub)
						sec.Options = append(sec.Options, VGPUOption{
							ID:               synthID,
							Name:             synthName,
							ProfileSizeMiB:   sec.NominalGiB * 1024,
							FramebufferMiB:   fbMiB,
							FBReservationMiB: tmplProf.FBReservationMiB,
							GSPHeapMiB:       tmplProf.GSPHeapMiB,
							Instances:        1,
							IsQType:          true,
						})
						sec.AnchorTypeID = synthID
						sec.AnchorTier = 2
					}
				}
			}
		}
	}

	return out, synthVgpuType, nil
}

func insertBeforePGPUEnd(pgpuTokens []xml.Token, extra []xml.Token) []xml.Token {
	if len(pgpuTokens) == 0 || len(extra) == 0 {
		return pgpuTokens
	}
	endIdx := len(pgpuTokens) - 1
	out := make([]xml.Token, 0, len(pgpuTokens)+len(extra)+2)
	out = append(out, pgpuTokens[:endIdx]...)
	out = append(out, xml.CharData("\n    "))
	out = append(out, extra...)
	out = append(out, xml.CharData("\n  "))
	out = append(out, pgpuTokens[endIdx])
	return out
}

func cloneSynthesizedVgpuType(tmplTokens []xml.Token, newID int, newName string, nominalGiB, fbMiB int) []xml.Token {
	profHex := fmt.Sprintf("0x%x", uint64(nominalGiB)<<30)
	fbHex := fmt.Sprintf("0x%x", uint64(fbMiB)<<20)

	var out []xml.Token
	curChild := ""
	wroteChild := false
	for i, tok := range tmplTokens {
		switch t := tok.(type) {
		case xml.StartElement:
			cp := t.Copy()
			if i == 0 && cp.Name.Local == "vgpuType" {
				setAttr(&cp.Attr, "id", strconv.Itoa(newID))
				setAttr(&cp.Attr, "name", newName)
			} else if cp.Name.Local == "profileSize" || cp.Name.Local == "framebuffer" {
				curChild = cp.Name.Local
				wroteChild = false
			}
			out = append(out, cp)
		case xml.CharData:
			if curChild == "profileSize" {
				if !wroteChild {
					out = append(out, xml.CharData(profHex))
					wroteChild = true
				}
			} else if curChild == "framebuffer" {
				if !wroteChild {
					out = append(out, xml.CharData(fbHex))
					wroteChild = true
				}
			} else {
				out = append(out, xml.CopyToken(t))
			}
		case xml.EndElement:
			if t.Name.Local == curChild && curChild != "" {
				if !wroteChild {
					if curChild == "profileSize" {
						out = append(out, xml.CharData(profHex))
					} else if curChild == "framebuffer" {
						out = append(out, xml.CharData(fbHex))
					}
				}
				curChild = ""
			}
			out = append(out, t)
		default:
			out = append(out, xml.CopyToken(tok))
		}
	}
	return out
}

func rewriteSupportedVgpuForSynth(subTokens []xml.Token, newID, count int) ([]xml.Token, bool) {
	scaled, ok := rewriteMaxVgpus(subTokens, count)
	if !ok || len(scaled) == 0 {
		return nil, false
	}
	if se, isStart := scaled[0].(xml.StartElement); isStart && se.Name.Local == "supportedVgpu" {
		cp := se.Copy()
		setAttr(&cp.Attr, "vgpuId", strconv.Itoa(newID))
		scaled[0] = cp
	}
	return scaled, true
}

func setAttr(attrs *[]xml.Attr, name, value string) {
	for i := range *attrs {
		if (*attrs)[i].Name.Local == name {
			(*attrs)[i].Value = value
			return
		}
	}
	*attrs = append(*attrs, xml.Attr{Name: xml.Name{Local: name}, Value: value})
}

func rewriteMaxVgpus(subTokens []xml.Token, count int) ([]xml.Token, bool) {
	var out []xml.Token
	found := false
	inMax := false
	wroteVal := false
	for _, tok := range subTokens {
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "maxVgpus" {
				found = true
				inMax = true
				wroteVal = false
			}
			out = append(out, t.Copy())
		case xml.CharData:
			if inMax {
				if !wroteVal {
					out = append(out, xml.CharData(strconv.Itoa(count)))
					wroteVal = true
				}
			} else {
				out = append(out, xml.CopyToken(t))
			}
		case xml.EndElement:
			if t.Name.Local == "maxVgpus" {
				if !wroteVal {
					out = append(out, xml.CharData(strconv.Itoa(count)))
				}
				inMax = false
			}
			out = append(out, t)
		default:
			out = append(out, xml.CopyToken(tok))
		}
	}
	return out, found
}

// ParseScaledCardOptions parses the scaled <pgpu> section matching card
// (TargetDevice + PresentedSubsystem(card.FBTotalMiB)) from an already-scaled
// vgpuConfig.xml (e.g. /var/lib/geforce-sriov/vgpuConfig.xml) and returns its
// offered VGPUOption slice in XML order.
func ParseScaledCardOptions(xmlData []byte, card CardInfo) ([]VGPUOption, error) {
	if card.FBTotalMiB <= 0 {
		return nil, fmt.Errorf("memory of %s cannot be read (fb_total_mib=0)", card.BDF)
	}
	profiles, err := ParseVGPUProfiles(xmlData)
	if err != nil {
		return nil, err
	}
	target := card.Device.Generation.Target()
	wantSub := PresentedSubsystem(card.FBTotalMiB)

	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse scaled vgpuConfig.xml: %w", err)
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart || se.Name.Local != "pgpu" {
			continue
		}
		pgpuTokens, devID, subsysID, err := readSubtreeTokens(dec, se)
		if err != nil {
			return nil, err
		}
		if devID != target.Device || subsysID != wantSub {
			continue
		}
		var opts []VGPUOption
		for i := 0; i < len(pgpuTokens); i++ {
			sv, ok := pgpuTokens[i].(xml.StartElement)
			if !ok || sv.Name.Local != "supportedVgpu" {
				continue
			}
			vgpuID, ok := parseXMLAttrInt(sv.Attr, "vgpuId")
			if !ok {
				continue
			}
			depth := 1
			inMax := false
			var maxBuf strings.Builder
			i++
			for i < len(pgpuTokens) && depth > 0 {
				switch t := pgpuTokens[i].(type) {
				case xml.StartElement:
					depth++
					if t.Name.Local == "maxVgpus" {
						inMax = true
						maxBuf.Reset()
					}
				case xml.CharData:
					if inMax {
						maxBuf.Write(t)
					}
				case xml.EndElement:
					if t.Name.Local == "maxVgpus" {
						inMax = false
					}
					depth--
				}
				i++
			}
			i-- // compensate for loop increment
			prof, hasProf := profiles[vgpuID]
			if !hasProf || prof.ProfileSizeMiB <= 0 || prof.GPUInstanceSize != 0 {
				continue
			}
			inst := parseXMLInt(maxBuf.String())
			if inst <= 0 {
				continue
			}
			opts = append(opts, VGPUOption{
				ID:               vgpuID,
				Name:             prof.Name,
				ProfileSizeMiB:   prof.ProfileSizeMiB,
				FramebufferMiB:   prof.FramebufferMiB,
				FBReservationMiB: prof.FBReservationMiB,
				GSPHeapMiB:       prof.GSPHeapMiB,
				Instances:        inst,
				IsQType:          prof.IsQType,
			})
		}
		return opts, nil
	}
	return nil, fmt.Errorf("scaled vgpuConfig.xml has no <pgpu> section 0x%04X/0x%04X for %s",
		target.Device, wantSub, card.BDF)
}

// ParseNvidiaSMIMemory parses output from:
//
//	nvidia-smi --query-gpu=pci.bus_id,memory.total --format=csv,noheader,nounits
//
// and returns a map of normalized BDF -> memory.total in MiB.
func ParseNvidiaSMIMemory(output string) map[devices.BDF]int {
	res := make(map[devices.BDF]int)
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		bdfStr, memStr, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		bdf, err := parseSMIBDF(strings.TrimSpace(bdfStr))
		if err != nil {
			continue
		}
		mib, err := strconv.Atoi(strings.TrimSpace(memStr))
		if err != nil || mib <= 0 {
			continue
		}
		res[bdf] = mib
	}
	return res
}

// parseSMIBDF accepts both 8-digit nvidia-smi domains ("00000000:03:00.0")
// and canonical 4-digit BDFs ("0000:03:00.0").
func parseSMIBDF(s string) (devices.BDF, error) {
	if strings.Count(s, ":") == 2 {
		dom, rest, _ := strings.Cut(s, ":")
		if len(dom) == 8 && strings.HasPrefix(dom, "0000") {
			s = dom[4:] + ":" + rest
		}
	}
	return devices.ParsePF(s)
}

// FormatVGPUDEnv renders /var/lib/geforce-sriov/vgpud-type-table.env for
// nvidia-vgpud and hook/gs_hook.c (NV_VGPU_CFG_FILE + GEFORCE_SRIOV_SUBSYSTEM_<addr>).
func FormatVGPUDEnv(tablePath string, cards []CardInfo, subsystems map[devices.BDF]uint16) []byte {
	var b strings.Builder
	b.WriteString("NV_VGPU_CFG_FILE=" + tablePath + "\n")
	for _, c := range cards {
		sub, ok := subsystems[c.BDF]
		if !ok || sub == 0 {
			continue
		}
		fmt.Fprintf(&b, "GEFORCE_SRIOV_SUBSYSTEM_%s=0x%04X\n", c.BDF.EnvSuffix(), sub)
	}
	return []byte(b.String())
}

// GenerateTypeTable queries any missing GPU memory via nvidia-smi, scales
// /usr/share/nvidia/vgpu/vgpuConfig.xml, and atomically writes:
//   - /var/lib/geforce-sriov/vgpuConfig.xml
//   - /var/lib/geforce-sriov/type-table
//   - /var/lib/geforce-sriov/vgpud-type-table.env
func GenerateTypeTable(ctx context.Context, h sys.Host, cfg config.Config, cards []CardInfo, driverVer string) (*TypeTableResult, error) {
	selected := make([]CardInfo, 0, len(cards))
	needSMI := false
	for _, c := range cards {
		if len(cfg.BDFs) > 0 && !cfg.HasCard(c.BDF) {
			continue
		}
		if c.FBTotalMiB <= 0 {
			needSMI = true
		}
		selected = append(selected, c)
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no selected GPUs for type table generation")
	}

	if needSMI {
		res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,memory.total", "--format=csv,noheader,nounits")
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("nvidia-smi memory query failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
		}
		memMap := ParseNvidiaSMIMemory(res.Stdout)
		for i := range selected {
			if selected[i].FBTotalMiB <= 0 {
				selected[i].FBTotalMiB = memMap[selected[i].BDF]
			}
		}
	}

	stockPath := h.RootPath(strings.TrimPrefix(config.StockVGPUConfigXML, "/"))
	stockXML, err := h.ReadFile(stockPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", stockPath, err)
	}

	scaled, err := ScaleVGPUConfigXML(stockXML, selected)
	if err != nil {
		return nil, err
	}

	stateDir := h.RootPath(strings.TrimPrefix(config.StateDir, "/"))
	if err := h.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", stateDir, err)
	}

	xmlPath := h.RootPath(strings.TrimPrefix(config.TypeTableXMLPath, "/"))
	recPath := h.RootPath(strings.TrimPrefix(config.TypeTableRecordPath, "/"))
	envPath := h.RootPath(strings.TrimPrefix(config.VGPUDEnvPath, "/"))

	changed := false
	if c, err := writeIfDifferent(h, xmlPath, scaled.XML, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", xmlPath, err)
	} else if c {
		changed = true
	}

	rec := config.TypeTableRecord{
		DriverVersion: driverVer,
		SourceSHA256:  sha256Hex(stockXML),
		OutputSHA256:  sha256Hex(scaled.XML),
		TypeTableRows: TypeTableRowsForMajor(devices.VersionMajor(driverVer)),
		CardMemoryGiB: scaled.CardMemoryGiB,
		CardSubsystem: scaled.CardSubsystems,
	}
	if c, err := writeIfDifferent(h, recPath, config.FormatTypeTableRecord(rec), 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", recPath, err)
	} else if c {
		changed = true
	}

	envBytes := FormatVGPUDEnv(config.TypeTableXMLPath, selected, scaled.CardSubsystems)
	if c, err := writeIfDifferent(h, envPath, envBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", envPath, err)
	} else if c {
		changed = true
	}

	// Ensure parent exists for /run/geforce-sriov/type-table-boot if boot ID is readable.
	if bootID, err := h.BootID(); err == nil && bootID != "" {
		runDir := h.RootPath(strings.TrimPrefix(config.RunDir, "/"))
		_ = h.MkdirAll(runDir, 0o755)
		bootStamp := h.RootPath(strings.TrimPrefix(config.TypeTableBootPath, "/"))
		_ = h.AtomicWriteFile(bootStamp, []byte(bootID+"\n"), 0o644)
	}

	return &TypeTableResult{
		Scaled:  scaled,
		XMLPath: filepath.Clean(xmlPath),
		EnvPath: filepath.Clean(envPath),
		RecPath: filepath.Clean(recPath),
		Changed: changed,
	}, nil
}

// blackwellMIGTier describes one stock 0x2BB5 Universal MIG (+gfx) tier in
// NVIDIA RM's compiled-in vgpuSmcTypeIdMappings[] table.
type blackwellMIGTier struct {
	PartitionFlag   uint32 // RM partitionFlag (0x8e QUARTER+gfx, 0x45 HALF+gfx, 0x20 FULL+gfx)
	Divisor         int    // GI memory divisor (4=QUARTER, 2=HALF, 1=FULL)
	GPUInstanceSize int    // <gpuInstanceSize> (1=QUARTER, 2=HALF, 4=FULL)
	MinGIMemGiB     int    // minimum GI VRAM in GiB to emit this tier
	TemplateID      int    // stock 0x2BB5 Q-series <vgpuType> template ID
	SharedPool      []int  // RM vgpuSmcTypeIdMappings[] IDs present in both R580 and R620
	R620Pool        []int  // additional R620-only RM vgpuSmcTypeIdMappings[] IDs
}

// blackwellMIGTiers lists stock 0x2BB5 Universal MIG tiers in XML emission order
// (QUARTER+gfx, HALF+gfx, FULL+gfx). Every ID is verified present in RM's
// compiled-in vgpuSmcTypeIdMappings[] for 0x2bb510de, requiring zero extra RM
// table patches (Tier 1).
var blackwellMIGTiers = []blackwellMIGTier{
	{
		PartitionFlag:   0x8e,
		Divisor:         4,
		GPUInstanceSize: 1,
		MinGIMemGiB:     2,
		TemplateID:      1546,
		SharedPool: []int{
			1546, 1547, 1548, 1549, 1550, 1551, 1552, 1553, 1554, 1555,
			1556, 1557, 1558, 1559, 1560, 1561, 1562, 1563,
			1604, 1606, 1607, 1608, 1609, 1610, 1611, 1612, 2158,
		},
		R620Pool: []int{2310},
	},
	{
		PartitionFlag:   0x45,
		Divisor:         2,
		GPUInstanceSize: 2,
		MinGIMemGiB:     2,
		TemplateID:      1564,
		SharedPool: []int{
			1564, 1565, 1566, 1567, 1568, 1569, 1570, 1571, 1572, 1573,
			1574, 1575, 1605, 1613, 1614, 1615, 1616,
		},
		R620Pool: []int{2311, 2312},
	},
	{
		PartitionFlag:   0x20,
		Divisor:         1,
		GPUInstanceSize: 4,
		MinGIMemGiB:     1,
		TemplateID:      1576,
		SharedPool: []int{
			1576, 1577, 1578, 1579, 1580, 1581, 1582, 1583, 1584, 1585,
			1586, 1587, 1617, 1618, 1619, 1620,
		},
		R620Pool: []int{2313},
	},
}

var blackwellMIGCandidateSizesGiB = []int{2, 4, 8, 12, 16, 24, 32, 48}

// blackwellMIGPartitionFlagByID returns the RM partitionFlag for a stock 0x2BB5
// Universal MIG vgpuTypeId, or (0, false) if id is not in any stock pool.
func blackwellMIGPartitionFlagByID(id int) (uint32, bool) {
	for _, tier := range blackwellMIGTiers {
		for _, pid := range tier.SharedPool {
			if pid == id {
				return tier.PartitionFlag, true
			}
		}
		for _, pid := range tier.R620Pool {
			if pid == id {
				return tier.PartitionFlag, true
			}
		}
	}
	return 0, false
}

// hasBlackwellMIGTemplates reports whether the stock XML contains the 0x2BB5
// Universal MIG FULL+gfx Q-series template <vgpuType> (id 1576) and a source
// 0x2BB5 <pgpu> with at least one <supportedVgpu> template.
func hasBlackwellMIGTemplates(profiles map[int]VGPUProfile, anchorRes *anchorResources) bool {
	if anchorRes == nil {
		return false
	}
	if _, ok := anchorRes.vgpuTypeTokens[1576]; !ok {
		return false
	}
	if p, ok := profiles[1576]; !ok || p.GPUInstanceSize <= 0 {
		return false
	}
	target := devices.GenBlackwell.Target()
	srcPGPU, ok := anchorRes.sourcePGPUs[pgpuKey{devID: target.Device, subsysID: target.Subsystem}]
	if !ok {
		return false
	}
	return firstSupportedVgpuTemplate(srcPGPU) != nil
}

func firstSupportedVgpuTemplate(pgpuTokens []xml.Token) []xml.Token {
	for i := 0; i < len(pgpuTokens); i++ {
		se, ok := pgpuTokens[i].(xml.StartElement)
		if !ok || se.Name.Local != "supportedVgpu" {
			continue
		}
		subStart := i
		depth := 1
		i++
		for i < len(pgpuTokens) && depth > 0 {
			switch pgpuTokens[i].(type) {
			case xml.StartElement:
				depth++
			case xml.EndElement:
				depth--
			}
			i++
		}
		cp := make([]xml.Token, i-subStart)
		for k := range cp {
			cp[k] = xml.CopyToken(pgpuTokens[subStart+k])
		}
		return cp
	}
	return nil
}

// migProfileMemorySplitMiB computes exact 32 MiB-aligned framebuffer,
// fbReservation, and gspHeapSize values in MiB satisfying:
//
//	profileSizeMiB (P*1024) == fbMiB + resMiB + gspMiB
//
// matching stock 0x2BB5 Universal MIG reservation ratios.
func migProfileMemorySplitMiB(profileGiB int) (fbMiB, resMiB, gspMiB int) {
	profMiB := profileGiB * 1024
	switch {
	case profileGiB <= 4:
		gspMiB = 32
	case profileGiB <= 12:
		gspMiB = 64
	case profileGiB <= 24:
		gspMiB = 128
	case profileGiB <= 48:
		gspMiB = 256
	default:
		gspMiB = 512
	}
	rawRes := (profMiB*55 + 999) / 1000
	resMiB = ((rawRes + 31) / 32) * 32
	if resMiB < 96 {
		resMiB = 96
	}
	fbMiB = profMiB - resMiB - gspMiB
	if fbMiB <= 0 {
		gspMiB = 32
		resMiB = 96
		fbMiB = profMiB - resMiB - gspMiB
	}
	return fbMiB, resMiB, gspMiB
}

func orderedBlackwellMIGPool(tier blackwellMIGTier, profiles map[int]VGPUProfile, hasR620Types bool) []int {
	pool := make([]int, 0, len(tier.SharedPool)+len(tier.R620Pool))
	// 1. Unused RM IDs shared by R580 and R620 first (zero stock <vgpuType> mutation).
	for _, id := range tier.SharedPool {
		if _, exists := profiles[id]; !exists {
			pool = append(pool, id)
		}
	}
	// 2. Unused R620-only RM IDs when scaling an R620+ XML.
	if hasR620Types {
		for _, id := range tier.R620Pool {
			if _, exists := profiles[id]; !exists {
				pool = append(pool, id)
			}
		}
	}
	// 3. Fallback to stock 0x2BB5 XML IDs (replaced in-place if needed for many VRAM classes).
	for _, id := range tier.SharedPool {
		if _, exists := profiles[id]; exists {
			pool = append(pool, id)
		}
	}
	if hasR620Types {
		for _, id := range tier.R620Pool {
			if _, exists := profiles[id]; exists {
				pool = append(pool, id)
			}
		}
	}
	return pool
}

// applyBlackwellMIGScaling emits Tier-1 scaled Universal MIG (+gfx) profiles
// for every GenBlackwell section using stock 0x2BB5 vgpuSmcTypeIdMappings[]
// pools. Every emitted tier always includes a unique maxInstancePerGI == 1
// anchor (P == giMemGiB), avoiding RM div-by-zero and missing 1:1 anchor errors.
func applyBlackwellMIGScaling(
	sections []ScaledSection,
	rewrittenSections [][]xml.Token,
	profiles map[int]VGPUProfile,
	anchorRes *anchorResources,
	usedTypeIDs map[int]bool,
) (synthTokens [][]xml.Token, replacedTokens map[int][]xml.Token) {
	replacedTokens = make(map[int][]xml.Token)

	var bwIndices []int
	for idx := range sections {
		if sections[idx].Generation == devices.GenBlackwell {
			bwIndices = append(bwIndices, idx)
		}
	}
	if len(bwIndices) == 0 {
		return nil, replacedTokens
	}

	target := devices.GenBlackwell.Target()
	srcPGPU, ok := anchorRes.sourcePGPUs[pgpuKey{devID: target.Device, subsysID: target.Subsystem}]
	if !ok {
		return nil, replacedTokens
	}
	subTmpl := firstSupportedVgpuTemplate(srcPGPU)
	if len(subTmpl) == 0 {
		return nil, replacedTokens
	}

	// R620+ XMLs introduce vGPU type IDs >= 2268 (RTX PRO 5000 72GB).
	hasR620Types := false
	for id := range profiles {
		if id >= 2268 {
			hasR620Types = true
			break
		}
	}

	for _, tier := range blackwellMIGTiers {
		tmplTypeToks, hasTmpl := anchorRes.vgpuTypeTokens[tier.TemplateID]
		if !hasTmpl {
			continue
		}
		pool := orderedBlackwellMIGPool(tier, profiles, hasR620Types)
		if len(pool) == 0 {
			continue
		}

		type tierAlloc struct {
			secIdx   int
			giMemGiB int
			sizes    []int // selected P values (anchor always included first)
			pending  []int // remaining sub-profile P candidates (largest to smallest)
		}

		var allocs []*tierAlloc
		for _, secIdx := range bwIndices {
			giMem := sections[secIdx].NominalGiB / tier.Divisor
			if giMem < tier.MinGIMemGiB {
				continue
			}
			// Only emit sub-profiles P where maxInstancePerGI = giMem/P >= 2,
			// so P == giMem is the UNIQUE maxInstancePerGI == 1 anchor per tier.
			// Also clamp maxInstancePerGI so total VFs across all tier.Divisor GIs
			// never exceeds devices.VFsMax (e.g. 96G FULL+gfx 2G would be 48 > 32).
			var subs []int
			for i := len(blackwellMIGCandidateSizesGiB) - 1; i >= 0; i-- {
				p := blackwellMIGCandidateSizesGiB[i]
				if p*2 <= giMem && giMem/p <= devices.VFsMax/tier.Divisor {
					subs = append(subs, p)
				}
			}
			allocs = append(allocs, &tierAlloc{
				secIdx:   secIdx,
				giMemGiB: giMem,
				pending:  subs,
			})
		}

		poolPos := 0
		// Pass 1: reserve the mandatory maxInstancePerGI == 1 anchor (P == giMemGiB)
		// for every eligible Blackwell section first.
		for _, a := range allocs {
			if poolPos >= len(pool) {
				break
			}
			a.sizes = append(a.sizes, a.giMemGiB)
			poolPos++
		}

		// Pass 2: distribute remaining pool IDs round-robin across eligible sections
		// that received an anchor.
		for poolPos < len(pool) {
			progressed := false
			for _, a := range allocs {
				if poolPos >= len(pool) {
					break
				}
				if len(a.sizes) == 0 || len(a.pending) == 0 {
					continue
				}
				a.sizes = append(a.sizes, a.pending[0])
				a.pending = a.pending[1:]
				poolPos++
				progressed = true
			}
			if !progressed {
				break
			}
		}

		// Assign concrete IDs sequentially from the pool in ascending P order per section.
		nextIDIdx := 0
		for _, a := range allocs {
			if len(a.sizes) == 0 {
				continue
			}
			sort.Ints(a.sizes)
			sec := &sections[a.secIdx]
			for _, p := range a.sizes {
				id := pool[nextIDIdx]
				nextIDIdx++
				usedTypeIDs[id] = true

				fbMiB, resMiB, gspMiB := migProfileMemorySplitMiB(p)
				mPGI := a.giMemGiB / p
				if mPGI < 1 {
					mPGI = 1
				}
				maxV := tier.Divisor * mPGI
				if maxV > devices.VFsMax {
					maxV = devices.VFsMax
				}
				name := fmt.Sprintf("NVIDIA RTX Pro 6000 Blackwell DC-%d-%dQ", tier.GPUInstanceSize, p)

				clonedType := cloneScaledMIGVgpuType(
					tmplTypeToks,
					id,
					name,
					p,
					fbMiB,
					resMiB,
					gspMiB,
					tier.GPUInstanceSize,
					mPGI,
				)
				if _, existed := profiles[id]; existed {
					replacedTokens[id] = clonedType
				} else {
					synthTokens = append(synthTokens, clonedType)
				}

				if supSub, ok := rewriteSupportedVgpuForSynth(subTmpl, id, maxV); ok {
					rewrittenSections[a.secIdx] = insertBeforePGPUEnd(rewrittenSections[a.secIdx], supSub)
					sec.MIGOptions = append(sec.MIGOptions, VGPUMIGOption{
						ID:               id,
						Name:             name,
						PartitionFlag:    tier.PartitionFlag,
						GPUInstanceSize:  tier.GPUInstanceSize,
						GIMemoryGiB:      a.giMemGiB,
						ProfileSizeMiB:   p * 1024,
						FramebufferMiB:   fbMiB,
						FBReservationMiB: resMiB,
						GSPHeapMiB:       gspMiB,
						MaxInstancePerGI: mPGI,
						MaxVgpus:         maxV,
					})
				}
			}
		}
	}

	return synthTokens, replacedTokens
}

func cloneScaledMIGVgpuType(
	tmplTokens []xml.Token,
	newID int,
	newName string,
	profileGiB, fbMiB, resMiB, gspMiB, giSize, maxInstancePerGI int,
) []xml.Token {
	repl := map[string]string{
		"profileSize":      fmt.Sprintf("0x%x", uint64(profileGiB)<<30),
		"framebuffer":      fmt.Sprintf("0x%x", uint64(fbMiB)<<20),
		"fbReservation":    fmt.Sprintf("0x%x", uint64(resMiB)<<20),
		"gspHeapSize":      fmt.Sprintf("0x%x", uint64(gspMiB)<<20),
		"gpuInstanceSize":  strconv.Itoa(giSize),
		"maxInstancePerGI": strconv.Itoa(maxInstancePerGI),
	}

	var out []xml.Token
	curChild := ""
	wroteChild := false
	for i, tok := range tmplTokens {
		switch t := tok.(type) {
		case xml.StartElement:
			cp := t.Copy()
			if i == 0 && cp.Name.Local == "vgpuType" {
				setAttr(&cp.Attr, "id", strconv.Itoa(newID))
				setAttr(&cp.Attr, "name", newName)
			} else if _, ok := repl[cp.Name.Local]; ok {
				curChild = cp.Name.Local
				wroteChild = false
			}
			out = append(out, cp)
		case xml.CharData:
			if curChild != "" {
				if !wroteChild {
					out = append(out, xml.CharData(repl[curChild]))
					wroteChild = true
				}
			} else {
				out = append(out, xml.CopyToken(t))
			}
		case xml.EndElement:
			if curChild != "" && t.Name.Local == curChild {
				if !wroteChild {
					out = append(out, xml.CharData(repl[curChild]))
				}
				curChild = ""
			}
			out = append(out, t)
		default:
			out = append(out, xml.CopyToken(tok))
		}
	}
	return out
}

// ParseScaledCardMIGOptions parses the scaled Blackwell Universal MIG
// (gpuInstanceSize > 0) profiles offered in card's <pgpu> section of an
// already-scaled vgpuConfig.xml.
func ParseScaledCardMIGOptions(xmlData []byte, card CardInfo) ([]VGPUMIGOption, error) {
	if card.FBTotalMiB <= 0 {
		return nil, fmt.Errorf("memory of %s cannot be read (fb_total_mib=0)", card.BDF)
	}
	profiles, err := ParseVGPUProfiles(xmlData)
	if err != nil {
		return nil, err
	}
	target := card.Device.Generation.Target()
	wantSub := PresentedSubsystem(card.FBTotalMiB)
	nomGiB := NominalMemGiB(card.FBTotalMiB)

	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse scaled vgpuConfig.xml: %w", err)
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart || se.Name.Local != "pgpu" {
			continue
		}
		pgpuTokens, devID, subsysID, err := readSubtreeTokens(dec, se)
		if err != nil {
			return nil, err
		}
		if devID != target.Device || subsysID != wantSub {
			continue
		}
		var opts []VGPUMIGOption
		for i := 0; i < len(pgpuTokens); i++ {
			sv, ok := pgpuTokens[i].(xml.StartElement)
			if !ok || sv.Name.Local != "supportedVgpu" {
				continue
			}
			vgpuID, ok := parseXMLAttrInt(sv.Attr, "vgpuId")
			if !ok {
				continue
			}
			depth := 1
			inMax := false
			var maxBuf strings.Builder
			i++
			for i < len(pgpuTokens) && depth > 0 {
				switch t := pgpuTokens[i].(type) {
				case xml.StartElement:
					depth++
					if t.Name.Local == "maxVgpus" {
						inMax = true
						maxBuf.Reset()
					}
				case xml.CharData:
					if inMax {
						maxBuf.Write(t)
					}
				case xml.EndElement:
					if t.Name.Local == "maxVgpus" {
						inMax = false
					}
					depth--
				}
				i++
			}
			i--
			prof, hasProf := profiles[vgpuID]
			if !hasProf || prof.ProfileSizeMiB <= 0 || prof.GPUInstanceSize <= 0 {
				continue
			}
			maxV := parseXMLInt(maxBuf.String())
			if maxV <= 0 {
				continue
			}
			pflag, _ := blackwellMIGPartitionFlagByID(vgpuID)
			giMem := nomGiB
			switch pflag {
			case 0x45:
				giMem = nomGiB / 2
			case 0x8e:
				giMem = nomGiB / 4
			}
			opts = append(opts, VGPUMIGOption{
				ID:               vgpuID,
				Name:             prof.Name,
				PartitionFlag:    pflag,
				GPUInstanceSize:  prof.GPUInstanceSize,
				GIMemoryGiB:      giMem,
				ProfileSizeMiB:   prof.ProfileSizeMiB,
				FramebufferMiB:   prof.FramebufferMiB,
				FBReservationMiB: prof.FBReservationMiB,
				GSPHeapMiB:       prof.GSPHeapMiB,
				MaxInstancePerGI: prof.MaxInstancePerGI,
				MaxVgpus:         maxV,
			})
		}
		return opts, nil
	}
	return nil, fmt.Errorf("scaled vgpuConfig.xml has no <pgpu> section 0x%04X/0x%04X for %s",
		target.Device, wantSub, card.BDF)
}
