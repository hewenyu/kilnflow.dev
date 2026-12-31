package autoscale

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func buildOnlineFleet(runners []RunnerSnapshot) (fleet []*virtualNode, emptyPermanents []*scheduler.NativeRunner) {
	for _, r := range runners {
		if !r.Online || r.Drain {
			continue
		}
		pool := r.Pool
		if pool == "" {
			pool = store.DefaultPool
		}
		if !r.Ephemeral {
			emptyPermanents = append(emptyPermanents, &scheduler.NativeRunner{
				ID:        r.ID,
				Name:      r.Name,
				Pool:      pool,
				Online:    true,
				Platforms: slices.Clone(r.Platforms),
				Executors: slices.Clone(r.Executors),
				Cap:       r.Cap,
			})
		}
		if r.Running > 0 {
			continue
		}
		nr := &scheduler.NativeRunner{
			ID:         r.ID,
			Name:       r.Name,
			Pool:       pool,
			Online:     true,
			Ephemeral:  r.Ephemeral,
			Spot:       r.Spot,
			Platforms:  slices.Clone(r.Platforms),
			Executors:  slices.Clone(r.Executors),
			Cap:        r.Cap,
			LegacyFree: r.LegacyFree,
			Running:    0,
		}
		fleet = append(fleet, &virtualNode{runner: nr})
	}
	return fleet, emptyPermanents
}

func buildInFlightSlots(inFlight []InstanceSnapshot, tplByID map[int64]TemplateSnapshot, now time.Time) []*inFlightSlot {
	var slots []*inFlightSlot
	for _, inst := range inFlight {
		if inst.State != "" && inst.State != InstanceCreating && inst.State != InstanceBooting {
			continue
		}
		tpl, ok := tplByID[inst.TemplateID]
		if !ok {
			continue
		}
		bootDur := inst.EstimatedBoot
		if bootDur <= 0 {
			bootDur = tpl.effectiveBoot()
			if tpl.CacheDiskEnabled && !inst.HasWarmDisk {
				bootDur += tpl.effectiveColdCachePenalty()
			}
		}
		var elapsed time.Duration
		if !inst.CreatedAt.IsZero() && !now.IsZero() && now.After(inst.CreatedAt) {
			elapsed = now.Sub(inst.CreatedAt)
		}
		nr := templateRunner(tpl)
		nr.ID = inst.ID
		slots = append(slots, &inFlightSlot{
			id:      inst.ID,
			runner:  nr,
			readyIn: max(bootDur-elapsed, 0),
		})
	}
	slices.SortFunc(slots, func(a, b *inFlightSlot) int {
		return cmp.Compare(a.id, b.id)
	})
	return slots
}

func claimInFlightSlot(slots []*inFlightSlot, req scheduler.Requirements, avoidSpot bool) bool {
	var best *inFlightSlot
	for _, slot := range slots {
		if slot.assigned {
			continue
		}
		if avoidSpot && slot.runner.Spot {
			continue
		}
		if !canAcceptNow(slot.runner, req) {
			continue
		}
		if best == nil || inFlightSlotBetter(slot, best, req) {
			best = slot
		}
	}
	if best == nil {
		return false
	}
	best.assigned = true
	return true
}

func inFlightSlotBetter(a, b *inFlightSlot, req scheduler.Requirements) bool {
	if a.readyIn != b.readyIn {
		return a.readyIn < b.readyIn
	}
	if scheduler.OutranksNative(a.runner, b.runner, req) {
		return true
	}
	if scheduler.OutranksNative(b.runner, a.runner, req) {
		return false
	}
	return a.id < b.id
}

func estimateNewVMCost(t TemplateSnapshot, hasWarmDisk bool, bootDur, execDur time.Duration) float64 {
	totalRuntime := bootDur + execDur + t.FastIdleTimeout
	runtimeSec := int64(math.Ceil(totalRuntime.Seconds()))
	vmCost := EstimateInstanceCost(t.costSpec(), runtimeSec).TotalUSD
	var diskCost float64
	if t.CacheDiskEnabled && !hasWarmDisk {
		diskCost = t.coldCacheDiskIncrementalCost()
	}
	_, spotRetryCost := t.spotRetryOverhead(bootDur, execDur)
	return vmCost + diskCost + spotRetryCost
}
