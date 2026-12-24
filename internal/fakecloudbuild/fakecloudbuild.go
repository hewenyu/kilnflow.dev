// Package fakecloudbuild 是 Google Cloud Build REST v1 和 OAuth token 端点的进程内替身，供 internal/cloudbuild 和
// Cloud Build Provider 的测试使用。
//
// 端点：
//   - POST /token：服务账号 JWT bearer 换 access token（校验 RS256 签名、iss、aud、scope、有效期）。
//   - POST /v1/projects/{p}/locations/{l}/builds：创建 build，返回 Operation（metadata.build）。
//   - GET  /v1/projects/{p}/locations/{l}/builds?filter=tags="x"：按 tag 列出（按创建时间倒序，支持分页）。
//   - GET  /v1/projects/{p}/locations/{l}/builds/{id}：取 build；不存在时 404。
//   - POST /v1/projects/{p}/locations/{l}/builds/{id}:cancel：取消；已经结束时 400 FAILED_PRECONDITION，不存在时 404。
//
// 请求体中有未知字段时返回 400（与 Google API 相同），字段名写错的请求会被发现。build 的状态只由测试推进（Set）。
package fakecloudbuild

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Email 是替身签发的服务账号。
	Email = "runner@fake-project.iam.gserviceaccount.com"
	// Project 是替身密钥中的项目。
	Project = "fake-project"
	// KeyTokenURI 是替身密钥里写的 token_uri；它不可达，客户端必须不采用它。
	KeyTokenURI = "https://token-uri-from-key.invalid/token" //nolint:gosec // 不可达的地址，不是凭据

	scope             = "https://www.googleapis.com/auth/cloud-platform"
	jwtBearerGrant    = "urn:ietf:params:oauth:grant-type:jwt-bearer" //nolint:gosec // OAuth grant type 的名字，不是凭据
	maxAssertionLife  = time.Hour
	defaultTokenLife  = time.Hour
	defaultPageSize   = 50
	keyBits           = 2048
	tokenBytes        = 24
	idBytes           = 16
	createTimeBase    = "2026-01-01T00:00:00Z"
	consoleBuildsBase = "https://console.cloud.google.com/cloud-build/builds"
	maxRequestBody    = 1 << 20
)

var (
	buildsPath  = regexp.MustCompile(`^/v1/projects/([^/]+)/locations/([^/]+)/builds(?:/([^/:]+)(:cancel)?)?$`)
	tagFilter   = regexp.MustCompile(`^tags="([^"]*)"$`)
	durationFmt = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?s$`)
	tagFmt      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	saFmt       = regexp.MustCompile(`^projects/[^/]+/serviceAccounts/[^/]+$`)
)

var (
	machineTypes = []string{"UNSPECIFIED", "N1_HIGHCPU_8", "N1_HIGHCPU_32", "E2_HIGHCPU_8", "E2_HIGHCPU_32", "E2_MEDIUM", "E2_STANDARD_2"}
	loggingModes = []string{"LOGGING_UNSPECIFIED", "LEGACY", "GCS_ONLY", "STACKDRIVER_ONLY", "CLOUD_LOGGING_ONLY", "NONE"}
	endStatuses  = []string{"SUCCESS", "FAILURE", "INTERNAL_ERROR", "TIMEOUT", "CANCELLED", "EXPIRED"}
)

// Build 是替身保存的 build（Cloud Build 的 JSON 字段名，与 internal/cloudbuild 各自定义）。
type Build struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	ProjectID      string       `json:"projectId"`
	Status         string       `json:"status"`
	StatusDetail   string       `json:"statusDetail,omitempty"`
	Steps          []Step       `json:"steps"`
	Timeout        string       `json:"timeout,omitempty"`
	QueueTTL       string       `json:"queueTtl,omitempty"`
	Tags           []string     `json:"tags,omitempty"`
	Options        *Options     `json:"options,omitempty"`
	ServiceAccount string       `json:"serviceAccount,omitempty"`
	LogsBucket     string       `json:"logsBucket,omitempty"`
	LogURL         string       `json:"logUrl"`
	CreateTime     string       `json:"createTime"`
	FailureInfo    *FailureInfo `json:"failureInfo,omitempty"`
}

// Step 是 build 的一个 step。
type Step struct {
	Name     string   `json:"name"`
	Args     []string `json:"args,omitempty"`
	Env      []string `json:"env,omitempty"`
	Status   string   `json:"status,omitempty"`
	ExitCode int      `json:"exitCode,omitempty"`
}

// Options 是 build 的选项。
type Options struct {
	MachineType string `json:"machineType,omitempty"`
	Logging     string `json:"logging,omitempty"`
}

// FailureInfo 是 FAILURE 的原因。
type FailureInfo struct {
	Type   string `json:"type"`
	Detail string `json:"detail"`
}

// State 是测试为一个 build 设置的状态。ExitCode 写到第一个 step 上。
type State struct {
	Status        string
	StatusDetail  string
	FailureType   string
	FailureDetail string
	ExitCode      int
}

type build struct {
	Build
	location string
	// hidden 是这个 build 还要在多少次匹配的列表请求中被隐藏（模拟列表延迟可见）。
	hidden int
}

type createFault int

const (
	createNormal createFault = iota
	createDrop
	createFailAfterApply
	createReject
)

type fault struct {
	method string
	status int
	n      int
}

// Server 是内存中的 Cloud Build。
type Server struct {
	// URL 是 API 基址，TokenURL 是 token 端点。
	URL      string
	TokenURL string

	srv   *httptest.Server
	key   *rsa.PrivateKey
	keyID string

	mu            sync.Mutex
	tokens        map[string]time.Time
	tokenLife     time.Duration
	tokenRequests int
	tokenFaults   []fault
	builds        map[string]*build
	seq           int
	nextCreate    createFault
	createStatus  int
	createCode    string
	createMessage string
	listLag       int
	faults        []fault
	requests      []string
}

// New 启动替身。
func New() *Server {
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		panic(fmt.Sprintf("生成 RSA 密钥：%v", err))
	}
	s := &Server{key: key, keyID: randomHex(idBytes), tokens: map[string]time.Time{}, tokenLife: defaultTokenLife, builds: map[string]*build{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	s.TokenURL = s.srv.URL + "/token"
	return s
}

// Close 关闭替身。
func (s *Server) Close() { s.srv.Close() }

// Client 返回连到替身的 http.Client。
func (s *Server) Client() *http.Client { return s.srv.Client() }

// KeyJSON 返回替身认可的服务账号 JSON key（token_uri 是不可达的 KeyTokenURI）。
func (s *Server) KeyJSON() []byte {
	der, err := x509.MarshalPKCS8PrivateKey(s.key)
	if err != nil {
		panic(fmt.Sprintf("编码私钥：%v", err))
	}
	b, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     Project,
		"private_key_id": s.keyID,
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   Email,
		"client_id":      "100000000000000000000",
		"token_uri":      KeyTokenURI,
	})
	if err != nil {
		panic(fmt.Sprintf("编码密钥：%v", err))
	}
	return b
}

// SetTokenLifetime 设置之后签发的 access token 的 expires_in。
func (s *Server) SetTokenLifetime(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenLife = d
}

// RevokeTokens 让已经签发的 access token 全部失效（之后 API 返回 401）。
func (s *Server) RevokeTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.tokens)
}

// Tokens 返回当前有效的 access token。
func (s *Server) Tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.tokens))
	for t := range s.tokens {
		out = append(out, t)
	}
	return out
}

// TokenRequests 返回 token 端点收到的请求数。
func (s *Server) TokenRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenRequests
}

// FailNextToken 让接下来 n 个 token 请求得到 status（不签发）。
func (s *Server) FailNextToken(status, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenFaults = append(s.tokenFaults, fault{status: status, n: n})
}

// FailNext 让接下来 n 个方法为 method 的 API 请求得到 status，不做任何处理。
func (s *Server) FailNext(method string, status, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, fault{method: method, status: status, n: n})
}

// DropNextCreate 让下一次创建照常保存 build，然后不回响应直接断开连接。
func (s *Server) DropNextCreate() { s.setCreateFault(createDrop, 0, "", "") }

// FailNextCreateAfterApply 让下一次创建照常保存 build，但返回 status（如 503）。
func (s *Server) FailNextCreateAfterApply(status int) {
	s.setCreateFault(createFailAfterApply, status, "UNAVAILABLE", "fake: backend unavailable")
}

// RejectNextCreate 让下一次创建不保存 build，返回 status 和 google.rpc 状态 code。
func (s *Server) RejectNextCreate(status int, code, message string) {
	s.setCreateFault(createReject, status, code, message)
}

func (s *Server) setCreateFault(f createFault, status int, code, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCreate, s.createStatus, s.createCode, s.createMessage = f, status, code, message
}

// SetListLag 让之后创建的每个 build 在前 n 次匹配到它的列表请求中不出现。
func (s *Server) SetListLag(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listLag = n
}

// Insert 直接放入一个 QUEUED 的 build（不经过创建接口），返回它的 ID。
func (s *Server) Insert(location string, tags ...string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.newBuild(Project, location, Build{Tags: tags, Steps: []Step{{Name: "fake"}}})
	return b.ID
}

// Set 设置 build 的状态。
func (s *Server) Set(id string, st State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.builds[id]
	if !ok {
		panic("fakecloudbuild: 没有 build " + id)
	}
	b.Status, b.StatusDetail = st.Status, st.StatusDetail
	b.FailureInfo = nil
	if st.FailureType != "" {
		b.FailureInfo = &FailureInfo{Type: st.FailureType, Detail: st.FailureDetail}
	}
	if len(b.Steps) > 0 {
		b.Steps[0].ExitCode = st.ExitCode
		if slices.Contains(endStatuses, st.Status) {
			b.Steps[0].Status = st.Status
		}
	}
}

// Builds 返回全部 build 的副本，按创建顺序。
func (s *Server) Builds() []Build {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Build, 0, len(s.builds))
	for _, b := range s.builds {
		out = append(out, cloneBuild(b.Build))
	}
	slices.SortFunc(out, func(a, b Build) int { return strings.Compare(a.CreateTime, b.CreateTime) })
	return out
}

// Requests 返回收到的 API 请求（"METHOD 路径"，不含 token 端点）。
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Count 返回方法为 method、路径以 suffix 结尾的 API 请求数。
func (s *Server) Count(method, suffix string) int {
	n := 0
	for _, r := range s.Requests() {
		m, p, _ := strings.Cut(r, " ")
		if m == method && strings.HasSuffix(p, suffix) {
			n++
		}
	}
	return n
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		s.serveToken(w, r)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	status := s.takeFault(&s.faults, r.Method)
	s.mu.Unlock()
	if status != 0 {
		writeError(w, status, http.StatusText(status), "fake: injected failure")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Request had invalid authentication credentials.")
		return
	}
	m := buildsPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "unknown path")
		return
	}
	project, location, id, cancel := m[1], m[2], m[3], m[4] != ""
	switch {
	case id == "" && r.Method == http.MethodPost:
		s.create(w, r, project, location)
	case id == "" && r.Method == http.MethodGet:
		s.list(w, r, project, location)
	case cancel && r.Method == http.MethodPost:
		s.cancel(w, r, project, location, id)
	case !cancel && r.Method == http.MethodGet:
		s.get(w, project, location, id)
	default:
		writeError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
	}
}

func (s *Server) takeFault(faults *[]fault, method string) int {
	for i, f := range *faults {
		if f.method != "" && f.method != method {
			continue
		}
		(*faults)[i].n--
		if (*faults)[i].n <= 0 {
			*faults = slices.Delete(*faults, i, i+1)
		}
		return f.status
	}
	return 0
}

func (s *Server) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.tokens[tok]
	return ok && time.Now().Before(exp)
}

func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.tokenRequests++
	status := s.takeFault(&s.tokenFaults, "")
	s.mu.Unlock()
	if status != 0 {
		writeJSON(w, status, map[string]string{"error": "temporarily_unavailable", "error_description": "fake: injected failure"})
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	if r.PostForm.Get("grant_type") != jwtBearerGrant {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	if problem := s.checkAssertion(r.PostForm.Get("assertion")); problem != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": problem})
		return
	}
	tok := "ya29.fake-" + randomHex(tokenBytes)
	s.mu.Lock()
	life := s.tokenLife
	s.tokens[tok] = time.Now().Add(life)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int64(life / time.Second)})
}

func (s *Server) checkAssertion(assertion string) string {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return "assertion is not a JWT"
	}
	var header struct {
		Alg, Typ, Kid string
	}
	var claims struct {
		Iss, Scope, Aud, Sub string
		Iat, Exp             int64
	}
	if decodeSegment(parts[0], &header) != nil || decodeSegment(parts[1], &claims) != nil {
		return "malformed JWT"
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "malformed signature"
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	switch {
	case header.Alg != "RS256" || header.Typ != "JWT":
		return "unsupported JWT header"
	case header.Kid != "" && header.Kid != s.keyID:
		return "unknown key id"
	case rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, sum[:], sig) != nil:
		return "Invalid JWT Signature."
	case claims.Iss != Email:
		return "unknown issuer"
	case claims.Aud != s.TokenURL:
		return "Invalid JWT: aud"
	case !slices.Contains(strings.Fields(claims.Scope), scope):
		return "missing scope"
	case claims.Sub != "":
		return "unexpected sub"
	case claims.Exp <= claims.Iat || time.Duration(claims.Exp-claims.Iat)*time.Second > maxAssertionLife:
		return "Invalid JWT: exp"
	}
	return ""
}

func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, project, location string) {
	var in Build
	if err := decodeStrict(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid JSON payload received. "+err.Error())
		return
	}
	if problem := validateCreate(&in); problem != "" {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", problem)
		return
	}
	s.mu.Lock()
	f, status, code, msg := s.nextCreate, s.createStatus, s.createCode, s.createMessage
	s.nextCreate = createNormal
	if f == createReject {
		s.mu.Unlock()
		writeError(w, status, code, msg)
		return
	}
	b := s.newBuild(project, location, in)
	b.hidden = s.listLag
	out := cloneBuild(b.Build)
	s.mu.Unlock()
	switch f {
	case createDrop:
		hijackClose(w)
	case createFailAfterApply:
		writeError(w, status, "UNAVAILABLE", "fake: backend unavailable")
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"name": "operations/build/" + project + "/" + base64.RawURLEncoding.EncodeToString([]byte(out.ID)),
			"metadata": map[string]any{
				"@type": "type.googleapis.com/google.devtools.cloudbuild.v1.BuildOperationMetadata",
				"build": out,
			},
		})
	}
}

// decodeStrict 按 Google API 的规则解析请求体：字段名必须与 JSON 名完全相同（encoding/json 不区分大小写，单靠
// DisallowUnknownFields 发现不了 queueTTL 这样的写法）。
func decodeStrict(r *http.Request, v any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var raw, want any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(canon, &want); err != nil {
		return err
	}
	return exactNames(raw, want, "")
}

func exactNames(raw, want any, path string) error {
	switch r := raw.(type) {
	case map[string]any:
		w, _ := want.(map[string]any)
		for k, v := range r {
			wv, ok := w[k]
			if !ok {
				if isEmpty(v) {
					continue
				}
				return fmt.Errorf("unknown name %q at '%s'", k, path)
			}
			if err := exactNames(v, wv, path+"."+k); err != nil {
				return err
			}
		}
	case []any:
		w, _ := want.([]any)
		for i, v := range r {
			if i < len(w) {
				if err := exactNames(v, w[i], fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func isEmpty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case float64:
		return v == 0
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

const maxBuildTimeoutSeconds = 24 * 60 * 60

func validBuildTimeout(s string) bool {
	if !durationFmt.MatchString(s) {
		return false
	}
	secs, err := strconv.ParseFloat(strings.TrimSuffix(s, "s"), 64)
	return err == nil && secs > 0 && secs <= maxBuildTimeoutSeconds
}

func validateCreate(b *Build) string {
	switch {
	case b.ID != "" || b.Status != "" || b.LogURL != "" || b.CreateTime != "":
		return "output only fields set"
	case len(b.Steps) == 0:
		return "Build must have at least one step"
	case b.Timeout != "" && !validBuildTimeout(b.Timeout):
		return "invalid timeout: must be positive and at most 86400s"
	case b.QueueTTL != "" && !durationFmt.MatchString(b.QueueTTL):
		return "invalid queueTtl"
	case b.ServiceAccount != "" && !saFmt.MatchString(b.ServiceAccount):
		return "invalid service account"
	}
	for _, st := range b.Steps {
		if st.Name == "" {
			return "step name is required"
		}
	}
	for _, t := range b.Tags {
		if !tagFmt.MatchString(t) {
			return fmt.Sprintf("invalid build tag %q", t)
		}
	}
	logging := ""
	if o := b.Options; o != nil {
		if o.MachineType != "" && !slices.Contains(machineTypes, o.MachineType) {
			return "invalid machineType"
		}
		if o.Logging != "" && !slices.Contains(loggingModes, o.Logging) {
			return "invalid logging"
		}
		logging = o.Logging
	}
	if b.ServiceAccount != "" && b.LogsBucket == "" && logging != "CLOUD_LOGGING_ONLY" && logging != "NONE" {
		return "if 'build.service_account' is specified, the build must either (a) specify 'build.logs_bucket', " +
			"(b) use the REGIONAL_USER_OWNED_BUCKET build.options.default_logs_bucket_behavior option, " +
			"or (c) use either CLOUD_LOGGING_ONLY / NONE logging options"
	}
	return ""
}

func (s *Server) newBuild(project, location string, in Build) *build {
	s.seq++
	id := randomUUID()
	base, _ := time.Parse(time.RFC3339, createTimeBase)
	b := &build{Build: cloneBuild(in), location: location}
	b.ID = id
	b.ProjectID = project
	b.Name = "projects/" + project + "/locations/" + location + "/builds/" + id
	b.Status = "QUEUED"
	b.CreateTime = base.Add(time.Duration(s.seq) * time.Second).Format(time.RFC3339Nano)
	b.LogURL = consoleBuildsBase + "/" + location + "/" + id + "?project=" + project
	s.builds[id] = b
	return b
}

func (s *Server) lookup(project, location, id string) (*build, bool) {
	b, ok := s.builds[id]
	if !ok || b.ProjectID != project || b.location != location {
		return nil, false
	}
	return b, true
}

func (s *Server) get(w http.ResponseWriter, project, location, id string) {
	s.mu.Lock()
	b, ok := s.lookup(project, location, id)
	var out Build
	if ok {
		out = cloneBuild(b.Build)
	}
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, project, location string) {
	q := r.URL.Query()
	m := tagFilter.FindStringSubmatch(q.Get("filter"))
	if m == nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unsupported filter")
		return
	}
	pageSize := defaultPageSize
	if v := q.Get("pageSize"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid pageSize")
			return
		}
		pageSize = n
	}
	offset := 0
	if v := q.Get("pageToken"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid page token")
			return
		}
		offset = n
	}
	s.mu.Lock()
	var match []Build
	for _, b := range s.builds {
		if b.ProjectID != project || b.location != location || !slices.Contains(b.Tags, m[1]) {
			continue
		}
		if b.hidden > 0 {
			b.hidden--
			continue
		}
		match = append(match, cloneBuild(b.Build))
	}
	s.mu.Unlock()
	slices.SortFunc(match, func(a, b Build) int { return strings.Compare(b.CreateTime, a.CreateTime) })
	resp := map[string]any{}
	if offset < len(match) {
		end := min(offset+pageSize, len(match))
		resp["builds"] = match[offset:end]
		if end < len(match) {
			resp["nextPageToken"] = strconv.Itoa(end)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request, project, location, id string) {
	var in struct {
		Name      string `json:"name"`
		ProjectID string `json:"projectId"`
		ID        string `json:"id"`
	}
	if err := decodeStrict(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid JSON payload received. "+err.Error())
		return
	}
	s.mu.Lock()
	b, ok := s.lookup(project, location, id)
	var out Build
	ended := false
	if ok {
		ended = slices.Contains(endStatuses, b.Status)
		if !ended {
			b.Status = "CANCELLED"
		}
		out = cloneBuild(b.Build)
	}
	s.mu.Unlock()
	switch {
	case !ok:
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
	case (in.Name != "" && in.Name != out.Name) || (in.ID != "" && in.ID != id) || (in.ProjectID != "" && in.ProjectID != project):
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "request body does not match the path")
	case ended:
		writeError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "build is already in a terminal state")
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func cloneBuild(b Build) Build {
	b.Tags = slices.Clone(b.Tags)
	b.Steps = slices.Clone(b.Steps)
	for i := range b.Steps {
		b.Steps[i].Args = slices.Clone(b.Steps[i].Args)
		b.Steps[i].Env = slices.Clone(b.Steps[i].Env)
	}
	if b.Options != nil {
		o := *b.Options
		b.Options = &o
	}
	if b.FailureInfo != nil {
		f := *b.FailureInfo
		b.FailureInfo = &f
	}
	return b
}

func hijackClose(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic("fakecloudbuild: ResponseWriter 不支持 Hijack")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		panic(fmt.Sprintf("fakecloudbuild: Hijack：%v", err))
	}
	_ = conn.Close()
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": message, "status": code}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomUUID() string {
	h := randomHex(idBytes)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
