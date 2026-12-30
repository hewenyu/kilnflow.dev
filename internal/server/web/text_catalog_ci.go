package web

// 服务端给出的基础消息（登录、错误页、账号绑定、通用失败与 API 未登录）。
// 新增消息时在对应的 *MessageSpecs 中登记，并在两种语言的词典中加上文案。
const (
	msgLoginTitle          msgID = "login.pageTitle"
	msgLoginNoticeExpired  msgID = "login.noticeExpired"
	msgLoginNoticeRevoked  msgID = "login.noticeRevoked"
	msgLoginNoticeLogout   msgID = "login.noticeLogout"
	msgLoginErrAdminOff    msgID = "login.errTokenDisabled"
	msgLoginErrAdminEmpty  msgID = "login.errTokenEmpty"
	msgLoginErrAdminWrong  msgID = "login.errTokenInvalid"
	msgLoginErrRateLimited msgID = "login.errRateLimited"

	msgErrLinkRetry          msgID = "error.linkRetry"
	msgErrLinkBack           msgID = "error.linkBack"
	msgErrLinkRuns           msgID = "error.linkRuns"
	msgErrLinkLogin          msgID = "error.linkLogin"
	msgErrLinkLoginAsAdmin   msgID = "error.linkLoginAsAdmin"
	msgErrLinkBackToLogin    msgID = "error.linkBackToLogin"
	msgErrLinkRelogin        msgID = "error.linkRelogin"
	msgErrLinkGitHubRelogin  msgID = "error.linkGitHubRelogin"
	msgErrLinkGitHubRetry    msgID = "error.linkGitHubRetry"
	msgErrLinkAccount        msgID = "error.linkAccount"
	msgErrServerHeading      msgID = "error.serverHeading"
	msgErrServerReasonGet    msgID = "error.serverReasonGet"
	msgErrServerReasonPost   msgID = "error.serverReasonPost"
	msgErrNotFoundHeading    msgID = "error.notFoundHeading"
	msgErrNotFoundReason     msgID = "error.notFoundReason"
	msgErrBadRequestHeading  msgID = "error.badRequestHeading"
	msgErrFormInvalid        msgID = "error.formInvalid"
	msgErrForbiddenHeading   msgID = "error.forbiddenHeading"
	msgErrForbiddenReason    msgID = "error.forbiddenReason"
	msgErrCSRFHeading        msgID = "error.csrfHeading"
	msgErrCSRFReason         msgID = "error.csrfReason"
	msgErrOAuthOffHeading    msgID = "error.oauthDisabledHeading"
	msgErrOAuthOffReason     msgID = "error.oauthDisabledReason"
	msgErrOAuthBadHeading    msgID = "error.oauthInvalidHeading"
	msgErrOAuthBadReason     msgID = "error.oauthInvalidReason"
	msgErrOAuthBrowserReason msgID = "error.oauthOtherBrowserReason"
	msgErrOAuthExpHeading    msgID = "error.oauthExpiredHeading"
	msgErrOAuthExpReason     msgID = "error.oauthExpiredReason"
	msgErrOAuthDenyHeading   msgID = "error.oauthDeniedHeading"
	msgErrOAuthDenyReason    msgID = "error.oauthDeniedReason"
	msgErrOAuthNoAccHeading  msgID = "error.oauthNoAccessHeading"
	msgErrOAuthNoAccReason   msgID = "error.oauthNoAccessReason"
	msgErrOAuthFailHeading   msgID = "error.oauthFailedHeading"
	msgErrOAuthFailReason    msgID = "error.oauthFailedReason"
	msgErrBindBadHeading     msgID = "error.bindInvalidHeading"
	msgErrBindBadReason      msgID = "error.bindInvalidReason"

	msgAccountBound   msgID = "account.bound"
	msgAccountUnbound msgID = "account.unbound"

	// 操作失败时的通用说明（内部错误只给错误编号，见 failureText）。
	msgActionInternal msgID = "action.internalError"
	// 页面脚本调用的接口：未登录。
	msgAPIUnauthorized msgID = "api.unauthorized"
)

// 总览与 CI 运行（总览、运行列表、启动构建、run 和 job 详情、日志）的消息。
const (
	msgNavOverview msgID = "nav.overview"
	msgNavRuns     msgID = "nav.runs"

	msgSetupReposTitle    msgID = "overview.setupReposTitle"
	msgSetupReposText     msgID = "overview.setupReposText"
	msgSetupReposAction   msgID = "overview.setupReposAction"
	msgSetupRunnerTitle   msgID = "overview.setupRunnerTitle"
	msgSetupRunnerText    msgID = "overview.setupRunnerText"
	msgSetupRunnerAction  msgID = "overview.setupRunnerAction"
	msgSetupBindTitle     msgID = "overview.setupBindTitle"
	msgSetupBindText      msgID = "overview.setupBindText"
	msgSetupBindAction    msgID = "overview.setupBindAction"
	msgSetupTokenTitle    msgID = "overview.setupTokenTitle"
	msgSetupTokenText     msgID = "overview.setupTokenText"
	msgSetupTokenAction   msgID = "overview.setupTokenAction"
	msgRunStateQueued     msgID = "runState.queued"
	msgRunStateActive     msgID = "runState.active"
	msgRunStateSucceeded  msgID = "runState.succeeded"
	msgRunStateFailed     msgID = "runState.failed"
	msgRunStateCancelled  msgID = "runState.cancelled"
	msgRunStateSkipped    msgID = "runState.skipped"
	msgRunNewTitle        msgID = "runNew.pageTitle"
	msgRunNewPickRepo     msgID = "runNew.errPickRepo"
	msgRunNewRepoMissing  msgID = "runNew.errRepoMissing"
	msgRunNewPickWorkflow msgID = "runNew.errPickWorkflow"
	msgRunNewWfMissing    msgID = "runNew.errWorkflowMissing"
	msgRunNewWfNoDispatch msgID = "runNew.errNotDispatchable"
	msgRunNewRefNotFound  msgID = "runNew.errRefNotFound"
	msgRunNewInputs       msgID = "runNew.errInputs"
	msgRunNewDispatched   msgID = "runNew.dispatched"

	msgInputNoEquals      msgID = "runNew.inputNoEquals"
	msgInputNoName        msgID = "runNew.inputNoName"
	msgInputBadName       msgID = "runNew.inputBadName"
	msgInputDuplicate     msgID = "runNew.inputDuplicate"
	msgInputMissing       msgID = "runNew.inputMissing"
	msgInputNotBool       msgID = "runNew.inputNotBoolean"
	msgInputNotChoice     msgID = "runNew.inputNotChoice"
	msgInputUndeclared    msgID = "runNew.inputUndeclared"
	msgRunTitle           msgID = "run.pageTitle"
	msgRunTitleFirst      msgID = "run.pageTitleFirst"
	msgRunTitleRerun      msgID = "run.pageTitleRerun"
	msgRunNotFound        msgID = "run.notFound"
	msgRunActDispatch     msgID = "run.activityDispatch"
	msgRunActCancel       msgID = "run.activityCancel"
	msgRunActRerun        msgID = "run.activityRerun"
	msgRunActRerunFailed  msgID = "run.activityRerunFailed"
	msgRunActRerunAll     msgID = "run.activityRerunAll"
	msgRunActRerunNoCache msgID = "run.activityRerunNoCache"
	msgRunActRerunJob     msgID = "run.activityRerunJob"
	msgRunCancelled       msgID = "run.cancelRequested"
	msgRunCancelFailed    msgID = "run.cancelFailed"
	msgRunCancelFailedRef msgID = "run.cancelFailedRef"
	msgRunRerunCreated    msgID = "run.rerunCreated"
	msgRunRerunFailed     msgID = "run.rerunFailed"
	msgRunRerunFailedRef  msgID = "run.rerunFailedRef"

	msgJobNotFound          msgID = "job.notFound"
	msgJobRerunNotFound     msgID = "job.rerunNotFound"
	msgJobAttemptPublish    msgID = "job.attemptPublish"
	msgJobAttemptInvalid    msgID = "job.attemptInvalid"
	msgJobAttemptMissing    msgID = "job.attemptMissing"
	msgJobOutputGone        msgID = "job.outputGone"
	msgJobLogPurged         msgID = "job.logPurged"
	msgJobLogNoOutput       msgID = "job.logNoOutput"
	msgJobLogPublishPending msgID = "job.logPublishPending"
	msgJobLogReused         msgID = "job.logReused"
	msgJobLogCached         msgID = "job.logCached"
	msgJobLogSkipped        msgID = "job.logSkipped"
	msgJobLogQueued         msgID = "job.logQueued"
	msgJobLogNotRun         msgID = "job.logNotRun"
	msgJobLogNone           msgID = "job.logNone"

	msgLogBadAttempt         msgID = "log.errBadAttempt"
	msgLogBadOffset          msgID = "log.errBadOffset"
	msgLogJobNotFound        msgID = "log.errJobNotFound"
	msgLogJobAttemptNotFound msgID = "log.errJobAttemptNotFound"
	msgLogServer             msgID = "log.errServer"
)

func coreMessageSpecs() map[msgID]msgSpec {
	return map[msgID]msgSpec{
		msgLoginTitle: {}, msgLoginNoticeExpired: {}, msgLoginNoticeRevoked: {}, msgLoginNoticeLogout: {},
		msgLoginErrAdminOff: {}, msgLoginErrAdminEmpty: {}, msgLoginErrAdminWrong: {}, msgLoginErrRateLimited: {},

		msgErrLinkRetry: {}, msgErrLinkBack: {}, msgErrLinkRuns: {}, msgErrLinkLogin: {}, msgErrLinkLoginAsAdmin: {},
		msgErrLinkBackToLogin: {}, msgErrLinkRelogin: {}, msgErrLinkGitHubRelogin: {}, msgErrLinkGitHubRetry: {}, msgErrLinkAccount: {},
		msgErrServerHeading: {}, msgErrServerReasonGet: {}, msgErrServerReasonPost: {},
		msgErrNotFoundHeading: {}, msgErrNotFoundReason: {}, msgErrBadRequestHeading: {}, msgErrFormInvalid: {},
		msgErrForbiddenHeading: {}, msgErrForbiddenReason: {params: map[string]paramKind{argLogin: paramString}},
		msgErrCSRFHeading: {}, msgErrCSRFReason: {},
		msgErrOAuthOffHeading: {}, msgErrOAuthOffReason: {}, msgErrOAuthBadHeading: {}, msgErrOAuthBadReason: {}, msgErrOAuthBrowserReason: {},
		msgErrOAuthExpHeading: {}, msgErrOAuthExpReason: {params: map[string]paramKind{argCount: paramInt}},
		msgErrOAuthDenyHeading: {}, msgErrOAuthDenyReason: {},
		msgErrOAuthNoAccHeading: {}, msgErrOAuthNoAccReason: {params: map[string]paramKind{argLogin: paramString}},
		msgErrOAuthFailHeading: {}, msgErrOAuthFailReason: {}, msgErrBindBadHeading: {}, msgErrBindBadReason: {},

		msgAccountBound:   {params: map[string]paramKind{argLogin: paramString}, flash: true},
		msgAccountUnbound: {flash: true},

		msgActionInternal:  {params: map[string]paramKind{argRef: paramString}},
		msgAPIUnauthorized: {},
	}
}

func ciMessageSpecs() map[msgID]msgSpec {
	return map[msgID]msgSpec{
		msgNavOverview: {}, msgNavRuns: {},
		msgSetupReposTitle: {}, msgSetupReposText: {}, msgSetupReposAction: {},
		msgSetupRunnerTitle: {}, msgSetupRunnerText: {}, msgSetupRunnerAction: {},
		msgSetupBindTitle: {}, msgSetupBindText: {}, msgSetupBindAction: {},
		msgSetupTokenTitle: {}, msgSetupTokenText: {}, msgSetupTokenAction: {},
		msgRunStateQueued: {}, msgRunStateActive: {}, msgRunStateSucceeded: {}, msgRunStateFailed: {}, msgRunStateCancelled: {}, msgRunStateSkipped: {},

		msgRunNewTitle: {}, msgRunNewPickRepo: {}, msgRunNewPickWorkflow: {},
		msgRunNewRepoMissing:  {params: map[string]paramKind{argRepo: paramString}},
		msgRunNewWfMissing:    {params: map[string]paramKind{argGitRef: paramString, argFile: paramString}},
		msgRunNewWfNoDispatch: {params: map[string]paramKind{argFile: paramString}},
		msgRunNewRefNotFound:  {params: map[string]paramKind{argGitRef: paramString}},
		msgRunNewInputs:       {params: map[string]paramKind{argCount: paramInt}},
		msgRunNewDispatched:   {flash: true},
		msgInputNoEquals:      {params: map[string]paramKind{argLine: paramInt, argText: paramString}},
		msgInputNoName:        {params: map[string]paramKind{argLine: paramInt}},
		msgInputBadName:       {params: map[string]paramKind{argLine: paramInt, argName: paramString}},
		msgInputDuplicate:     {params: map[string]paramKind{argLine: paramInt, argName: paramString, argFirst: paramInt}},
		msgInputMissing:       {params: map[string]paramKind{argName: paramString}},
		msgInputNotBool:       {params: map[string]paramKind{argName: paramString}},
		msgInputNotChoice:     {params: map[string]paramKind{argName: paramString, argOptions: paramString}},
		msgInputUndeclared:    {params: map[string]paramKind{argName: paramString}},

		msgRunTitle:           {params: map[string]paramKind{argID: paramInt}},
		msgRunTitleFirst:      {params: map[string]paramKind{argID: paramInt}},
		msgRunTitleRerun:      {params: map[string]paramKind{argID: paramInt, argN: paramInt}},
		msgRunNotFound:        {params: map[string]paramKind{argValue: paramString}},
		msgRunActDispatch:     {},
		msgRunActCancel:       {},
		msgRunActRerun:        {params: map[string]paramKind{argN: paramInt}},
		msgRunActRerunFailed:  {params: map[string]paramKind{argN: paramInt}},
		msgRunActRerunAll:     {params: map[string]paramKind{argN: paramInt}},
		msgRunActRerunNoCache: {params: map[string]paramKind{argN: paramInt}},
		msgRunActRerunJob:     {params: map[string]paramKind{argJob: paramInt, argN: paramInt}},
		msgRunCancelled:       {flash: true},
		msgRunCancelFailed:    {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgRunCancelFailedRef: {params: map[string]paramKind{argRef: paramString}, flash: true},
		msgRunRerunCreated:    {params: map[string]paramKind{argN: paramInt}, flash: true},
		msgRunRerunFailed:     {params: map[string]paramKind{argReason: paramString}, flash: true},
		msgRunRerunFailedRef:  {params: map[string]paramKind{argRef: paramString}, flash: true},

		msgJobNotFound:          {params: map[string]paramKind{argValue: paramString}},
		msgJobRerunNotFound:     {params: map[string]paramKind{argID: paramInt}},
		msgJobAttemptPublish:    {},
		msgJobAttemptInvalid:    {params: map[string]paramKind{argValue: paramString}},
		msgJobAttemptMissing:    {params: map[string]paramKind{argAttempt: paramInt}},
		msgJobOutputGone:        {params: map[string]paramKind{argOutput: paramString, argPath: paramString}, flash: true},
		msgJobLogPurged:         {},
		msgJobLogNoOutput:       {},
		msgJobLogPublishPending: {},
		msgJobLogReused:         {params: map[string]paramKind{argJob: paramInt}},
		msgJobLogCached:         {params: map[string]paramKind{argJob: paramInt}},
		msgJobLogSkipped:        {},
		msgJobLogQueued:         {},
		msgJobLogNotRun:         {},
		msgJobLogNone:           {},

		msgLogBadAttempt: {}, msgLogBadOffset: {},
		msgLogJobNotFound:        {params: map[string]paramKind{argID: paramInt}},
		msgLogJobAttemptNotFound: {params: map[string]paramKind{argID: paramInt, argAttempt: paramInt}},
		msgLogServer:             {params: map[string]paramKind{argRef: paramString}},
	}
}
