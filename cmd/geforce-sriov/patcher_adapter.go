// SPDX-License-Identifier: MIT

package main

import (
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/elfpatch"
)

// elfPatcher adapts internal/elfpatch to driver.Patcher.
type elfPatcher struct{}

var _ driver.Patcher = (*elfPatcher)(nil)

func newELFPatcher() *elfPatcher {
	return &elfPatcher{}
}

func (p *elfPatcher) PatchObject(data []byte, plan driver.PatchPlan) (*driver.PatchResult, error) {
	ep := elfpatch.PatchPlan{
		Major:               plan.Major,
		NeedVFCount:         plan.NeedVFCount,
		VFCountCfg:          plan.VFCountCfg,
		KeepBootDisplay:     plan.KeepBootDisplay,
		LiveMigration:       plan.LiveMigration,
		DCUnlocks:           plan.DCUnlocks,
		BlackwellMIG:        plan.BlackwellMIG,
		HetShortfall:        plan.HetShortfall,
		SkipBinaryScheduler: plan.SkipBinaryScheduler,
		P2P:                 plan.P2P,
	}
	res, err := elfpatch.PatchObject(data, ep)
	if err != nil {
		return nil, err
	}

	sites := make([]driver.PatchSite, len(res.Sites))
	for i, s := range res.Sites {
		sites[i] = driver.PatchSite{
			Name:        s.Name,
			FileOffset:  s.FileOffset,
			TextOffset:  s.TextOffset,
			Width:       s.Width,
			Function:    s.Function,
			Patched:     s.Patched,
			OldBytes:    append([]byte(nil), s.OldBytes...),
			NewBytes:    append([]byte(nil), s.NewBytes...),
			RelaOffset:  s.RelaOffset,
			RelaOffsets: append([]uint64(nil), s.RelaOffsets...),
		}
	}
	return &driver.PatchResult{
		Data:         res.Data,
		Sites:        sites,
		PatchsetHash: res.PatchsetHash,
	}, nil
}

func (p *elfPatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	return elfpatch.PatchGrCaps(data)
}

func (p *elfPatcher) CompareText(stockKO, patchedKO []byte, sites []driver.PatchSite) error {
	epSites := make([]elfpatch.PatchSite, len(sites))
	for i, s := range sites {
		epSites[i] = elfpatch.PatchSite{
			Name:        s.Name,
			FileOffset:  s.FileOffset,
			TextOffset:  s.TextOffset,
			Width:       s.Width,
			Function:    s.Function,
			Patched:     s.Patched,
			OldBytes:    append([]byte(nil), s.OldBytes...),
			NewBytes:    append([]byte(nil), s.NewBytes...),
			RelaOffset:  s.RelaOffset,
			RelaOffsets: append([]uint64(nil), s.RelaOffsets...),
		}
	}
	return elfpatch.CompareText(stockKO, patchedKO, epSites)
}

func (p *elfPatcher) ABICheck(coreKO string, modules []string, symversPath, wantVermagic string) error {
	return elfpatch.ABICheck(coreKO, modules, symversPath, wantVermagic)
}
