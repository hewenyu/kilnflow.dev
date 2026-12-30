package web

// CI Runner（列表、详情、注册、本地缓存、按台升级）的消息。
const (
	msgRunnersTitle     msgID = "runners.pageTitle"
	msgRunnerTitle      msgID = "runner.pageTitle"
	msgRunnerCacheTitle msgID = "runnerCache.pageTitle"
	msgRunnerNewTitle   msgID = "runnerNew.pageTitle"
	msgRunnerNotFound   msgID = "runner.notFound"
	msgRunnerOpUnknown  msgID = "runner.opUnknown"

	msgRunnerFilterOnline    msgID = "runnerFilter.online"
	msgRunnerFilterAccepting msgID = "runnerFilter.accepting"
	msgRunnerFilterPaused    msgID = "runnerFilter.paused"
	msgRunnerFilterBusy      msgID = "runnerFilter.busy"
	msgRunnerFilterOffline   msgID = "runnerFilter.offline"
	msgRunnerFilterRevoked   msgID = "runnerFilter.revoked"

	msgRunnerOpNotFound       msgID = "runnerOp.notFound"
	msgRunnerOpNotRevoked     msgID = "runnerOp.notRevoked"
	msgRunnerOpRevokedAlready msgID = "runnerOp.alreadyRevoked"
	msgRunnerOpFailed         msgID = "runnerOp.failed"
	msgRunnerOpFailedRef      msgID = "runnerOp.failedRef"
	msgRunnerOpDrained        msgID = "runnerOp.drained"
	msgRunnerOpDrainedBusy    msgID = "runnerOp.drainedBusy"
	msgRunnerOpUndrained      msgID = "runnerOp.undrained"
	msgRunnerOpUndrainedOff   msgID = "runnerOp.undrainedOffline"
	msgRunnerOpDeleted        msgID = "runnerOp.deleted"
	msgRunnerOpRevoked        msgID = "runnerOp.revoked"
	msgRunnerOpRevokedBusy    msgID = "runnerOp.revokedBusy"

	msgRunnerNewErrPool msgID = "runnerNew.errPool"
	msgRunnerNewErrName msgID = "runnerNew.errName"

	msgUpgradeOpUnknown       msgID = "runnerUpgrade.opUnknown"
	msgUpgradeRequested       msgID = "runnerUpgrade.requested"
	msgUpgradeRequestedOff    msgID = "runnerUpgrade.requestedOffline"
	msgUpgradeAlready         msgID = "runnerUpgrade.alreadyRequested"
	msgUpgradeCancelled       msgID = "runnerUpgrade.cancelled"
	msgUpgradeCheckRequested  msgID = "runnerUpgrade.checkRequested"
	msgUpgradeStartFailed     msgID = "runnerUpgrade.startFailed"
	msgUpgradeStartFailedRef  msgID = "runnerUpgrade.startFailedRef"
	msgUpgradeCancelFailed    msgID = "runnerUpgrade.cancelFailed"
	msgUpgradeCancelFailedRef msgID = "runnerUpgrade.cancelFailedRef"
	msgUpgradeCheckFailed     msgID = "runnerUpgrade.checkFailed"
	msgUpgradeCheckFailedRef  msgID = "runnerUpgrade.checkFailedRef"
	msgUpgradeRunnerMissing   msgID = "runnerUpgrade.runnerMissing"

	msgUpgradeReasonRevoked       msgID = "upgradeReason.revoked"
	msgUpgradeReasonUnsupported   msgID = "upgradeReason.unsupported"
	msgUpgradeReasonNoLauncher    msgID = "upgradeReason.noLauncher"
	msgUpgradeReasonDisabled      msgID = "upgradeReason.disabled"
	msgUpgradeReasonCheckFailed   msgID = "upgradeReason.checkFailed"
	msgUpgradeReasonNotChecked    msgID = "upgradeReason.notChecked"
	msgUpgradeReasonUpToDate      msgID = "upgradeReason.upToDate"
	msgUpgradeReasonNewer         msgID = "upgradeReason.newer"
	msgUpgradeReasonUpgrading     msgID = "upgradeReason.upgrading"
	msgUpgradeReasonLatestChanged msgID = "upgradeReason.latestChanged"
	msgUpgradeReasonNoPending     msgID = "upgradeReason.noPending"
	msgUpgradeReasonSwitching     msgID = "upgradeReason.switching"
	msgUpgradeReasonUnknown       msgID = "upgradeReason.unknown"

	msgCacheFormInvalid    msgID = "runnerCache.formInvalid"
	msgCachePurgeRequested msgID = "runnerCache.purgeRequested"
	msgCachePurgeFailed    msgID = "runnerCache.purgeFailed"
	msgCachePurgeFailedRef msgID = "runnerCache.purgeFailedRef"
	msgCacheRepoNotFound   msgID = "runnerCache.errRepoNotFound"
	msgCacheUnknownKind    msgID = "runnerCache.errUnknownKind"
	msgCacheNoteNoReport   msgID = "cacheNote.noReport"
	msgCacheNoteReport     msgID = "cacheNote.report"
	msgCacheNoteBusy       msgID = "cacheNote.busy"
	msgCacheNoteSharedKept msgID = "cacheNote.sharedKept"
	msgCacheNoteUnknown    msgID = "cacheNote.unknown"
)

func runnerMessageSpecs() map[msgID]msgSpec {
	return map[msgID]msgSpec{
		msgRunnersTitle: {}, msgRunnerNewTitle: {},
		msgRunnerTitle:        {params: map[string]paramKind{argName: paramString}},
		msgRunnerCacheTitle:   {params: map[string]paramKind{argName: paramString}},
		msgRunnerNotFound:     {params: map[string]paramKind{argName: paramString}},
		msgRunnerOpUnknown:    {},
		msgRunnerFilterOnline: {}, msgRunnerFilterAccepting: {}, msgRunnerFilterPaused: {},
		msgRunnerFilterBusy: {}, msgRunnerFilterOffline: {}, msgRunnerFilterRevoked: {},

		msgRunnerOpNotFound:       {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpNotRevoked:     {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpRevokedAlready: {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpFailed:         {params: map[string]paramKind{argName: paramString, argReason: paramString}, flash: true},
		msgRunnerOpFailedRef:      {params: map[string]paramKind{argName: paramString, argRef: paramString}, flash: true},
		msgRunnerOpDrained:        {params: map[string]paramKind{argName: paramString, argPoll: paramInt}, flash: true},
		msgRunnerOpDrainedBusy:    {params: map[string]paramKind{argName: paramString, argPoll: paramInt, argCount: paramInt}, flash: true},
		msgRunnerOpUndrained:      {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpUndrainedOff:   {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpDeleted:        {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpRevoked:        {params: map[string]paramKind{argName: paramString}, flash: true},
		msgRunnerOpRevokedBusy:    {params: map[string]paramKind{argName: paramString, argCount: paramInt, argLease: paramInt}, flash: true},

		msgRunnerNewErrPool: {}, msgRunnerNewErrName: {},

		msgUpgradeOpUnknown:       {},
		msgUpgradeRequested:       {params: map[string]paramKind{argName: paramString, argVersion: paramString}, flash: true},
		msgUpgradeRequestedOff:    {params: map[string]paramKind{argName: paramString, argVersion: paramString}, flash: true},
		msgUpgradeAlready:         {params: map[string]paramKind{argName: paramString, argVersion: paramString}, flash: true},
		msgUpgradeCancelled:       {params: map[string]paramKind{argName: paramString, argVersion: paramString}, flash: true},
		msgUpgradeCheckRequested:  {params: map[string]paramKind{argName: paramString, argPoll: paramInt}, flash: true},
		msgUpgradeStartFailed:     {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgUpgradeStartFailedRef:  {params: map[string]paramKind{argRef: paramString}, flash: true},
		msgUpgradeCancelFailed:    {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgUpgradeCancelFailedRef: {params: map[string]paramKind{argRef: paramString}, flash: true},
		msgUpgradeCheckFailed:     {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgUpgradeCheckFailedRef:  {params: map[string]paramKind{argRef: paramString}, flash: true},
		msgUpgradeRunnerMissing:   {params: map[string]paramKind{argName: paramString}, flash: true},

		// 不能升级的原因：页面数据中显示，也作为升级操作被拒绝后的提示（flash）
		msgUpgradeReasonRevoked:       {flash: true},
		msgUpgradeReasonUnsupported:   {params: map[string]paramKind{argProgram: paramString}, flash: true},
		msgUpgradeReasonNoLauncher:    {params: map[string]paramKind{argProgram: paramString}, flash: true},
		msgUpgradeReasonDisabled:      {flash: true},
		msgUpgradeReasonCheckFailed:   {params: map[string]paramKind{argDetail: paramString}, flash: true},
		msgUpgradeReasonNotChecked:    {flash: true},
		msgUpgradeReasonUpToDate:      {flash: true},
		msgUpgradeReasonNewer:         {params: map[string]paramKind{argCurrent: paramString, argLatest: paramString}, flash: true},
		msgUpgradeReasonUpgrading:     {params: map[string]paramKind{argVersion: paramString}, flash: true},
		msgUpgradeReasonLatestChanged: {params: map[string]paramKind{argLatest: paramString, argExpected: paramString}, flash: true},
		msgUpgradeReasonNoPending:     {flash: true},
		msgUpgradeReasonSwitching:     {params: map[string]paramKind{argVersion: paramString}, flash: true},
		msgUpgradeReasonUnknown:       {params: map[string]paramKind{argCode: paramString}, flash: true},

		msgCacheFormInvalid:    {flash: true},
		msgCachePurgeRequested: {params: map[string]paramKind{argID: paramInt, argName: paramString}, flash: true},
		msgCachePurgeFailed:    {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgCachePurgeFailedRef: {params: map[string]paramKind{argRef: paramString}, flash: true},
		msgCacheRepoNotFound:   {params: map[string]paramKind{argRepo: paramString}},
		msgCacheUnknownKind:    {params: map[string]paramKind{argValue: paramString}, flash: true},
		msgCacheNoteNoReport:   {},
		msgCacheNoteReport:     {params: map[string]paramKind{argAt: paramInt}},
		msgCacheNoteBusy:       {params: map[string]paramKind{argName: paramString, argCount: paramInt}},
		msgCacheNoteSharedKept: {},
		msgCacheNoteUnknown:    {params: map[string]paramKind{argCode: paramString}},
	}
}
