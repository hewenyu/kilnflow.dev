package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/server/web"
)

type fakeGcloudState struct {
	mu              sync.Mutex
	calls           [][]string
	disconnected    bool
	account         string
	cfgProject      string
	cfgRegion       string
	cfgZone         string
	projects        []gcloudProject
	projectNumber   string
	networks        []gcloudNetwork
	networksErr     error
	subnets         []gcloudSubnetwork
	subnetsErr      error
	serviceAccounts []gcloudServiceAccount
	enabledAPIs     []string
	wifPools        []gcloudWIFPool
	wifProviders    map[string][]gcloudWIFProvider
	wifByProject    map[string]map[string][]gcloudWIFProvider
	saIAMPolicy     *gcloudIAMPolicy
	saIAMErr        error
	projIAMPolicy   *gcloudIAMPolicy
	projIAMErr      error
	servicesErr     error
}

func newDefaultFakeGcloud(issuerURI string) *fakeGcloudState {
	const (
		projID  = "my-ci-proj"
		projNum = "123456789012"
		saEmail = "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com"
		pool    = "kiln"
		prov    = "kiln-oidc"
	)
	poolName := fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s", projNum, pool)
	provName := poolName + "/providers/" + prov
	return &fakeGcloudState{
		account:       "alice.admin@example.com",
		cfgProject:    projID,
		cfgRegion:     "asia-east1",
		cfgZone:       "asia-east1-b",
		projectNumber: projNum,
		projects: []gcloudProject{
			{ProjectID: projID, ProjectNumber: projNum, LifecycleState: "ACTIVE"},
		},
		networks: []gcloudNetwork{
			{Name: "default", AutoCreateSubnetworks: true},
			{Name: "ci-vpc", AutoCreateSubnetworks: false},
		},
		subnets: []gcloudSubnetwork{
			{
				Name:     "default",
				Network:  "https://www.googleapis.com/compute/v1/projects/" + projID + "/global/networks/default",
				Region:   "https://www.googleapis.com/compute/v1/projects/" + projID + "/regions/us-central1",
				SelfLink: "https://www.googleapis.com/compute/v1/projects/" + projID + "/regions/us-central1/subnetworks/default",
			},
			{
				Name:     "ci-sub",
				Network:  "https://www.googleapis.com/compute/v1/projects/" + projID + "/global/networks/ci-vpc",
				Region:   "https://www.googleapis.com/compute/v1/projects/" + projID + "/regions/asia-east1",
				SelfLink: "https://www.googleapis.com/compute/v1/projects/" + projID + "/regions/asia-east1/subnetworks/ci-sub",
			},
		},
		serviceAccounts: []gcloudServiceAccount{
			{Email: projNum + "-compute@developer.gserviceaccount.com", DisplayName: "Compute Engine default service account"},
			{Email: projID + "@appspot.gserviceaccount.com", DisplayName: "App Engine default service account"},
			{Email: "service-" + projNum + "@gcp-sa-compute.iam.gserviceaccount.com", DisplayName: "Compute Service Agent"},
			{Email: saEmail, DisplayName: "Kiln Autoscale Control Plane"},
		},
		enabledAPIs: []string{
			"compute.googleapis.com",
			"iamcredentials.googleapis.com",
			"sts.googleapis.com",
		},
		wifPools: []gcloudWIFPool{
			{Name: poolName, State: "ACTIVE"},
		},
		wifProviders: map[string][]gcloudWIFProvider{
			pool: {
				{
					Name:  provName,
					State: "ACTIVE",
					OIDC: &struct {
						IssuerURI        string   `json:"issuerUri"`
						AllowedAudiences []string `json:"allowedAudiences"`
					}{
						IssuerURI: issuerURI,
					},
				},
			},
		},
		saIAMPolicy: &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role: wifRoleName,
					Members: []string{
						fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s/subject/kiln:cloud:gcp:gcp-%s",
							projNum, pool, projID),
					},
				},
			},
		},
		projIAMPolicy: &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    "roles/compute.instanceAdmin.v1",
					Members: []string{"serviceAccount:" + saEmail},
				},
			},
		},
	}
}

func parseFakeGcloudCmd(args []string) (key, poolFlag, projFlag string) {
	var cmd []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--quiet" || arg == "--enabled" || strings.HasPrefix(arg, "--format="):
			continue
		case arg == "--configuration" || arg == "--location":
			i++
			continue
		case arg == "--project" && i+1 < len(args):
			projFlag = args[i+1]
			i++
			continue
		case arg == "--workload-identity-pool" && i+1 < len(args):
			poolFlag = args[i+1]
			i++
			continue
		case strings.HasPrefix(arg, "--"):
			continue
		default:
			cmd = append(cmd, arg)
		}
	}
	return strings.Join(cmd, " "), poolFlag, projFlag
}

func (f *fakeGcloudState) Run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slices.Clone(args))
	if f.disconnected {
		return nil, errors.New("gcloud 已断开连接")
	}

	key, poolFlag, projFlag := parseFakeGcloudCmd(args)
	switch {
	case key == "config list":
		var out gcloudConfigOutput
		out.Core.Account = f.account
		out.Core.Project = f.cfgProject
		out.Compute.Region = f.cfgRegion
		out.Compute.Zone = f.cfgZone
		return json.Marshal(out)
	case key == "projects list":
		return json.Marshal(f.projects)
	case strings.HasPrefix(key, "projects describe "):
		return f.describeProjectJSON(strings.TrimPrefix(key, "projects describe "))
	case key == "compute networks list":
		if f.networksErr != nil {
			return nil, f.networksErr
		}
		return json.Marshal(f.networks)
	case key == "compute networks subnets list":
		if f.subnetsErr != nil {
			return nil, f.subnetsErr
		}
		return json.Marshal(f.subnets)
	case key == "iam service-accounts list":
		return json.Marshal(f.serviceAccounts)
	case key == "services list":
		return f.listServicesJSON()
	case key == "iam workload-identity-pools list":
		return json.Marshal(f.wifPools)
	case key == "iam workload-identity-pools providers list":
		return json.Marshal(f.wifProviders[poolFlag])
	case strings.HasPrefix(key, "iam workload-identity-pools providers describe "):
		return f.describeWIFProviderJSON(projFlag, poolFlag, strings.TrimPrefix(key, "iam workload-identity-pools providers describe "))
	case strings.HasPrefix(key, "iam service-accounts get-iam-policy "):
		return marshalOptionalPolicy(f.saIAMPolicy, f.saIAMErr)
	case strings.HasPrefix(key, "projects get-iam-policy "):
		return marshalOptionalPolicy(f.projIAMPolicy, f.projIAMErr)
	default:
		return nil, fmt.Errorf("未模拟的只读 gcloud 命令：%v", args)
	}
}

func (f *fakeGcloudState) describeProjectJSON(pid string) ([]byte, error) {
	for _, p := range f.projects {
		if p.ProjectID == pid {
			return json.Marshal(p)
		}
	}
	return json.Marshal(gcloudProject{ProjectID: pid, ProjectNumber: f.projectNumber, LifecycleState: "ACTIVE"})
}

func (f *fakeGcloudState) listServicesJSON() ([]byte, error) {
	if f.servicesErr != nil {
		return nil, f.servicesErr
	}
	out := make([]gcloudEnabledService, 0, len(f.enabledAPIs))
	for _, api := range f.enabledAPIs {
		var s gcloudEnabledService
		s.State = "ENABLED"
		s.Config.Name = api
		out = append(out, s)
	}
	return json.Marshal(out)
}

func (f *fakeGcloudState) describeWIFProviderJSON(projFlag, poolFlag, provID string) ([]byte, error) {
	if byPool, ok := f.wifByProject[projFlag]; ok {
		for _, p := range byPool[poolFlag] {
			if lastSegment(p.Name) == provID {
				return json.Marshal(p)
			}
		}
		return nil, errors.New("ERROR: (gcloud.iam.workload-identity-pools.providers.describe) NOT_FOUND")
	}
	for _, p := range f.wifProviders[poolFlag] {
		if lastSegment(p.Name) == provID {
			return json.Marshal(p)
		}
	}
	return nil, errors.New("ERROR: (gcloud.iam.workload-identity-pools.providers.describe) NOT_FOUND")
}

func marshalOptionalPolicy(policy *gcloudIAMPolicy, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	if policy == nil {
		return json.Marshal(gcloudIAMPolicy{})
	}
	return json.Marshal(policy)
}

func (f *fakeGcloudState) recordedCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func runAppWithGcloud(t *testing.T, configPath, stdin string, runner gcloudRunner, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a := newApp(strings.NewReader(stdin), &stdout, &stderr)
	a.configPath = configPath
	a.gcloud = runner
	code := a.exitCode(t.Context(), a.execute(t.Context(), args))
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

type gcpImportRig struct {
	t            *testing.T
	db           *store.DB
	masterKey    []byte
	publicURL    string
	adminToken   string
	cfgPath      string
	srv          *httptest.Server
	fakeGCP      *httptest.Server
	iss          *oidc.Issuer
	asStore      *autoscale.Store
	now          atomic.Pointer[time.Time]
	failCompute  atomic.Bool
	stsCount     atomic.Int32
	iamCount     atomic.Int32
	computeCount atomic.Int32
	vmCreates    atomic.Int32
	lastToken    atomic.Value
}

func newGCPImportRig(t *testing.T, publicURL string) *gcpImportRig {
	t.Helper()
	db := store.New(pgtest.Pool(t))
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	rig := &gcpImportRig{
		t:          t,
		db:         db,
		masterKey:  masterKey,
		publicURL:  publicURL,
		adminToken: "gcp-import-admin-token-0123456789",
	}
	baseNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	rig.now.Store(&baseNow)
	rig.lastToken.Store("")

	rig.fakeGCP = httptest.NewServer(http.HandlerFunc(rig.handleFakeGCP))
	t.Cleanup(rig.fakeGCP.Close)

	rig.cfgPath = isolate(t)
	rig.startServer()
	return rig
}

func (r *gcpImportRig) startServer() {
	r.t.Helper()
	if r.srv != nil {
		r.srv.Close()
	}
	nowFn := func() time.Time { return *r.now.Load() }
	r.iss = oidc.New(r.db, oidc.Config{PublicURL: r.publicURL, MasterKey: r.masterKey, Now: nowFn})
	r.asStore = autoscale.NewStore(r.db, r.masterKey)
	drv := gcp.NewDriver(
		gcp.WithHTTPClient(r.fakeGCP.Client()),
		gcp.WithAPIURL(r.fakeGCP.URL),
		gcp.WithResourceManagerURL(r.fakeGCP.URL),
		gcp.WithTokenURL(r.fakeGCP.URL+"/oauth2/token"),
		gcp.WithSTSURL(r.fakeGCP.URL+"/sts"),
		gcp.WithIAMCredentialsURL(r.fakeGCP.URL),
		gcp.WithOIDCSigner(r.iss),
		gcp.WithNow(nowFn),
	)
	log := slog.New(slog.DiscardHandler)
	svc := admin.New(admin.Config{MasterKey: r.masterKey, PublicURL: r.publicURL}, admin.Deps{
		DB:        r.db,
		Autoscale: r.asStore,
		Cloud:     cloud.NewRegistry(drv),
		OIDC:      r.iss,
		Hub:       notify.NewHub(),
		Log:       log,
	})
	keys := auth.NewKeys([]byte("tok-key"), []byte("cas-key"), r.adminToken)
	dash, err := web.New(web.Config{
		PublicURL:           r.publicURL,
		Admins:              map[string]bool{"alice": true},
		MasterKeyConfigured: true,
	}, web.Deps{
		DB:      r.db,
		Admin:   svc,
		Keys:    keys,
		Log:     log,
		AppSlug: func() string { return "kiln-test" },
	})
	if err != nil {
		r.t.Fatal(err)
	}
	mux := http.NewServeMux()
	route, h := admin.NewHandler(svc, keys)
	mux.Handle(route, h)
	r.iss.Register(mux)
	dash.Register(mux)
	r.srv = httptest.NewServer(mux)
	r.t.Cleanup(func() {
		if r.srv != nil {
			r.srv.Close()
		}
	})
	if err := saveConfig(r.cfgPath, cliConfig{Server: r.srv.URL, Token: r.adminToken}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *gcpImportRig) handleFakeGCP(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.URL.Path == "/oauth2/token":
		r.iamCount.Add(1)
		tok := fmt.Sprintf("ya29.sa-secret-token-%d", r.iamCount.Load())
		r.lastToken.Store(tok)
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, tok)

	case req.URL.Path == "/sts":
		var body struct {
			SubjectToken string `json:"subjectToken"`
			Audience     string `json:"audience"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := verifyRS256JWTWithIssuer(r.t.Context(), r.iss, body.SubjectToken, body.Audience); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, err.Error())
			return
		}
		n := r.stsCount.Add(1)
		fmt.Fprintf(w, `{"access_token":"fed-secret-tok-%d","expires_in":3600}`, n)

	case strings.HasSuffix(req.URL.Path, ":generateAccessToken"):
		if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer fed-secret-tok-") {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"code":401,"message":"invalid federated token"}}`)
			return
		}
		n := r.iamCount.Add(1)
		tok := fmt.Sprintf("ya29.wif-secret-token-%d", n)
		r.lastToken.Store(tok)
		exp := r.now.Load().Add(time.Hour).Format(time.RFC3339)
		fmt.Fprintf(w, `{"accessToken":%q,"expireTime":%q}`, tok, exp)

	case strings.HasPrefix(req.URL.Path, "/compute/v1/projects/") && req.Method == http.MethodPost:
		r.vmCreates.Add(1)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)

	case strings.HasPrefix(req.URL.Path, "/compute/v1/projects/"):
		r.computeCount.Add(1)
		if r.failCompute.Load() {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"compute permission denied"}}`)
			return
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
			fmt.Fprint(w, `{"items":{}}`)
		case strings.Contains(req.URL.Path, "/global/networks/"):
			name := lastSegment(req.URL.Path)
			fmt.Fprintf(w, `{"name":%q}`, name)
		case strings.Contains(req.URL.Path, "/subnetworks/"):
			parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
			// compute/v1/projects/<p>/regions/<r>/subnetworks/<s>
			proj, reg, sub := parts[3], parts[5], parts[7]
			net := "ci-vpc"
			if sub == "default" {
				net = "default"
			}
			fmt.Fprintf(w, `{"name":%q,"region":"https://www.googleapis.com/compute/v1/projects/%s/regions/%s","network":"https://www.googleapis.com/compute/v1/projects/%s/global/networks/%s"}`,
				sub, proj, reg, proj, net)
		default:
			fmt.Fprintf(w, `{"name":%q}`, lastSegment(req.URL.Path))
		}

	case strings.HasSuffix(req.URL.Path, ":testIamPermissions"):
		var body struct {
			Permissions []string `json:"permissions"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": body.Permissions})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func verifyRS256JWTWithIssuer(ctx context.Context, iss *oidc.Issuer, jwtStr, wantAud string) error {
	parts := strings.Split(jwtStr, ".")
	if len(parts) != 3 {
		return errors.New("invalid jwt format")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return err
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil || hdr.Alg != "RS256" {
		return errors.New("unexpected alg")
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var claims struct {
		Iss string `json:"iss"`
		Aud string `json:"aud"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return err
	}
	if claims.Aud != wantAud {
		return fmt.Errorf("aud mismatch: %q != %q", claims.Aud, wantAud)
	}
	if claims.Sub == "" {
		return errors.New("empty sub")
	}
	jwksBytes, err := iss.PublishedJWKSJSON(ctx)
	if err != nil {
		return err
	}
	var jwks oidc.JWKS
	if err := json.Unmarshal(jwksBytes, &jwks); err != nil {
		return err
	}
	for _, k := range jwks.Keys {
		if k.Kid != hdr.Kid {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return err
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return err
		}
		pub := &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: int(new(big.Int).SetBytes(eBytes).Int64()),
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return err
		}
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig)
	}
	return fmt.Errorf("kid %q not found in JWKS", hdr.Kid)
}

func makeTestServiceAccountJSON(t *testing.T, email, keyID string) (rawJSON []byte, privPEM string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	b, err := json.Marshal(map[string]any{
		"type":           "service_account",
		"project_id":     "my-ci-proj",
		"private_key_id": keyID,
		"private_key":    pemStr,
		"client_email":   email,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b, pemStr
}

func assertWIFDryRunReadOnly(t *testing.T, rig *gcpImportRig, fg *fakeGcloudState, dry result) {
	t.Helper()
	if dry.code != exitOK {
		t.Fatalf("dry-run 失败：code=%d stdout=%s stderr=%s", dry.code, dry.stdout, dry.stderr)
	}
	dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
	if !dryOut.OK || !dryOut.DryRun || dryOut.Action != "create" || dryOut.Server != rig.srv.URL {
		t.Fatalf("dry-run 结果异常：%+v", dryOut)
	}
	d := dryOut.Discovered
	if d == nil || d.ProjectID.Value != "my-ci-proj" || d.ProjectNumber.Value != "123456789012" ||
		d.Network.Value != "global/networks/ci-vpc" || d.Subnetwork.Value != "regions/asia-east1/subnetworks/ci-sub" ||
		d.ServiceAccount.Value != "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com" ||
		d.VMServiceAccountEmail.Value != "" || d.OIDCInitialized {
		t.Fatalf("dry-run discovered 异常：%+v", d)
	}
	if d.GcloudAccountHint != "al***@example.com" || strings.Contains(dry.stdout, "alice.admin@example.com") {
		t.Fatalf("gcloud 账号脱敏异常：hint=%q", d.GcloudAccountHint)
	}
	if rig.stsCount.Load() != 0 || rig.computeCount.Load() != 0 {
		t.Fatalf("dry-run 不应触发远端请求：sts=%d compute=%d", rig.stsCount.Load(), rig.computeCount.Load())
	}
	for _, call := range fg.recordedCalls() {
		joined := strings.Join(call, " ")
		if !strings.Contains(joined, "--configuration ci-profile") {
			t.Errorf("gcloud 调用缺少 --configuration ci-profile：%v", call)
		}
		if strings.Contains(joined, "config set") || strings.Contains(joined, "keys create") || strings.Contains(joined, "add-iam-policy-binding") {
			t.Errorf("发现禁止的写操作 gcloud 命令：%v", call)
		}
	}
}

func assertWIFExecAndDashboardConsistent(t *testing.T, rig *gcpImportRig, execRes result) gcpImportResultJSON {
	t.Helper()
	if execRes.code != exitOK {
		t.Fatalf("正式导入失败：code=%d stdout=%s stderr=%s", execRes.code, execRes.stdout, execRes.stderr)
	}
	execOut := decodeJSON[gcpImportResultJSON](t, execRes.stdout)
	if !execOut.OK || execOut.DryRun || execOut.Action != "create" || execOut.Provider == nil {
		t.Fatalf("正式导入结果异常：%+v", execOut)
	}
	if execOut.Provider.AuthMode != gcp.AuthModeWIFOIDC || execOut.Provider.HasCredentials || execOut.Provider.VMServiceAccountEmail != "" {
		t.Fatalf("WIF 云账号字段异常：%+v", execOut.Provider)
	}
	v := execOut.Verification
	if v == nil || !v.OK || !slices.Contains(v.Verified, "compute.projects.get") ||
		!slices.Contains(v.Verified, "compute.instances.list") || !slices.Contains(v.Verified, "compute.networks.get") ||
		!slices.Contains(v.Verified, "compute.subnetworks.get") || !slices.Contains(v.Unverified, "compute.instances.live_create") {
		t.Fatalf("远端分项验证结果异常：%+v", v)
	}
	if rig.vmCreates.Load() != 0 {
		t.Fatalf("仅导入云账号不应创建 VM，实际 vmCreates=%d", rig.vmCreates.Load())
	}

	env := &cloudTestEnv{t: t, srv: rig.srv, adminToken: rig.adminToken}
	env.loginDashboard()
	dash := env.dashboardAutoscaling()
	if dash.Data.GlobalEnabled || len(dash.Data.Providers) != 1 || dash.Data.Providers[0].Name != "gcp-my-ci-proj" ||
		dash.Data.Providers[0].ProjectID != "my-ci-proj" || dash.Data.Providers[0].Network != "global/networks/ci-vpc" ||
		dash.Data.Providers[0].HasCredentials {
		t.Fatalf("Dashboard 读回与 CLI 导入不一致：global=%t providers=%+v", dash.Data.GlobalEnabled, dash.Data.Providers)
	}
	cliGet := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "get", "gcp-my-ci-proj")
	if cliGet.code != exitOK {
		t.Fatalf("cloud provider get 失败：%s", cliGet.stderr)
	}
	var getOut struct {
		OK       bool              `json:"ok"`
		Provider cloudProviderJSON `json:"provider"`
	}
	if err := json.Unmarshal([]byte(cliGet.stdout), &getOut); err != nil ||
		getOut.Provider.ID != dash.Data.Providers[0].ID ||
		getOut.Provider.Subnetwork != "regions/asia-east1/subnetworks/ci-sub" ||
		getOut.Provider.LastCheckedAt == 0 {
		t.Fatalf("CLI 读回异常：%s", cliGet.stdout)
	}
	return execOut
}

func TestGCPImportWIFDryRunExecuteDashboardConsistencyAndRenewalAfterRestart(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	dry := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--configuration", "ci-profile", "--json")
	assertWIFDryRunReadOnly(t, rig, fg, dry)

	execRes := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--configuration", "ci-profile", "--json")
	execOut := assertWIFExecAndDashboardConsistent(t, rig, execRes)

	again := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--json")
	if again.code != exitOK {
		t.Fatalf("重复导入失败：code=%d stdout=%s stderr=%s", again.code, again.stdout, again.stderr)
	}
	againOut := decodeJSON[gcpImportResultJSON](t, again.stdout)
	if !againOut.OK || againOut.Action != "unchanged" || againOut.Provider.ID != execOut.Provider.ID {
		t.Fatalf("重复执行应返回 unchanged 且保留同 ID：%+v", againOut)
	}

	fg.mu.Lock()
	fg.disconnected = true
	fg.mu.Unlock()
	prevSTS := rig.stsCount.Load()
	prevIAM := rig.iamCount.Load()
	expiredNow := rig.now.Load().Add(2 * time.Hour)
	rig.now.Store(&expiredNow)
	rig.startServer()

	retest := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "test", "gcp-my-ci-proj")
	if retest.code != exitOK {
		t.Fatalf("重启后 WIF 自动续期查询失败：code=%d stdout=%s stderr=%s", retest.code, retest.stdout, retest.stderr)
	}
	if rig.stsCount.Load() <= prevSTS || rig.iamCount.Load() <= prevIAM {
		t.Fatalf("重启+过期后应重新通过 STS/IAM 续期：sts %d->%d, iam %d->%d",
			prevSTS, rig.stsCount.Load(), prevIAM, rig.iamCount.Load())
	}
}

func TestGCPImportRegionSubnetConflictAndResolution(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")
	// 活动 gcloud 默认区域是 us-central1，但项目专用子网 ci-sub 在 asia-east1。
	fg.cfgRegion = "us-central1"
	fg.cfgZone = "us-central1-a"

	blocked := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
	if blocked.code != exitError {
		t.Fatalf("区域与专用子网冲突应返回退出码 1，实际 %d stdout=%s", blocked.code, blocked.stdout)
	}
	out := decodeJSON[gcpImportResultJSON](t, blocked.stdout)
	if out.OK || out.ErrorCode != "region_subnet_conflict" {
		t.Fatalf("期望 region_subnet_conflict，实际：%+v", out)
	}
	wantCand := "--region asia-east1 --network global/networks/ci-vpc --subnet regions/asia-east1/subnetworks/ci-sub"
	if !slices.Contains(out.Candidates, wantCand) {
		t.Fatalf("candidates 缺少 %q，实际：%v", wantCand, out.Candidates)
	}

	// 按候选项显式指定 --region 与 --subnet 后预览及执行均通过。
	resolved := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--region", "asia-east1",
		"--subnet", "regions/asia-east1/subnetworks/ci-sub", "--json")
	if resolved.code != exitOK {
		t.Fatalf("显式指定区域与子网后应通过：code=%d stdout=%s stderr=%s", resolved.code, resolved.stdout, resolved.stderr)
	}
	resOut := decodeJSON[gcpImportResultJSON](t, resolved.stdout)
	if !resOut.OK || resOut.Action != "create" ||
		resOut.Discovered.Region.Source != sourceFlag ||
		resOut.Discovered.Subnetwork.Source != sourceFlag ||
		resOut.Discovered.Network.Value != "global/networks/ci-vpc" {
		t.Fatalf("冲突解决后导入结果异常：%+v", resOut)
	}
}

func hasPrereqStatus(checks []gcpImportPrereqCheck, name, status string) bool {
	for _, p := range checks {
		if p.Name == name && p.Status == status {
			return true
		}
	}
	return false
}

func TestGCPImportPrerequisitesBlocking(t *testing.T) {
	t.Run("缺少 WIF Provider 阻塞并给出建池与离线 JWKS 指引", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.wifPools = nil
		fg.wifProviders = map[string][]gcloudWIFProvider{}

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "missing_wif_provider" {
			t.Fatalf("期望 missing_wif_provider：code=%d out=%+v", res.code, out)
		}
		steps := strings.Join(out.NextSteps, "\n")
		for _, want := range []string{"workload-identity-pools create", "--jwk-json-path", "kiln cloud oidc jwks", "roles/iam.workloadIdentityUser"} {
			if !strings.Contains(steps, want) {
				t.Fatalf("next_steps 缺少 %q：%v", want, out.NextSteps)
			}
		}
	})

	t.Run("缺少 WIF SA 绑定与 Compute 权限明确阻塞", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.saIAMPolicy = &gcloudIAMPolicy{}
		fg.projIAMPolicy = &gcloudIAMPolicy{}

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "missing_wif_iam_binding" {
			t.Fatalf("期望 missing_wif_iam_binding：code=%d out=%+v", res.code, out)
		}
		if !hasPrereqStatus(out.Prerequisites, "gcp.wif.iam_binding", prereqMissing) ||
			!hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("prerequisites 应报告缺失 WIF 绑定并将未见项目直绑的 Compute 权限标为 unverified：%+v", out.Prerequisites)
		}
	})

	t.Run("Server 非 HTTPS 时阻塞", func(t *testing.T) {
		const publicURL = "http://kiln.local:8080"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "oidc_not_https_ready" {
			t.Fatalf("期望 oidc_not_https_ready：code=%d out=%+v", res.code, out)
		}
	})
}

func TestGCPImportUnverifiedTruthfulnessAndSAFiltering(t *testing.T) {
	t.Run("本机无权查 IAM policy 时如实标为 unverified 而不误报 ok", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.saIAMErr = errors.New("ERROR: PERMISSION_DENIED: 403")
		fg.projIAMErr = errors.New("ERROR: PERMISSION_DENIED: 403")

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitOK {
			t.Fatalf("IAM policy 不可读时 dry-run 应如实标 unverified：code=%d stdout=%s", res.code, res.stdout)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if !hasPrereqStatus(out.Prerequisites, "gcp.wif.iam_binding", prereqUnverified) ||
			!hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("IAM 策略无权查询时必须标为 unverified：%+v", out.Prerequisites)
		}
	})

	t.Run("多自定义 SA 排除默认 SA 并返回 candidates", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.serviceAccounts = append(fg.serviceAccounts, gcloudServiceAccount{
			Email: "kiln-other@my-ci-proj.iam.gserviceaccount.com",
		})

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.ErrorCode != "ambiguous_service_account" || len(out.Candidates) != 2 {
			t.Fatalf("期望 ambiguous_service_account 与 2 个自定义 SA 候选项：code=%d out=%+v", res.code, out)
		}
		for _, c := range out.Candidates {
			if strings.Contains(c, "developer.gserviceaccount.com") || strings.Contains(c, "appspot.gserviceaccount.com") {
				t.Fatalf("候选项不应包含默认高权限 SA：%v", out.Candidates)
			}
		}
	})
}

func TestGCPImportUpdateFailurePreservesExistingConfig(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	first := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v1", "--max-instances", "6", "--json")
	if first.code != exitOK {
		t.Fatalf("首次导入失败：code=%d stdout=%s", first.code, first.stdout)
	}

	// 令远端 Compute 探测失败，尝试更新 cluster-tag 与 max-instances，应拒绝写入并保留原配置。
	rig.failCompute.Store(true)
	updFail := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v2", "--max-instances", "15", "--json")
	if updFail.code != exitError {
		t.Fatalf("探测失败时更新应返回非零退出码，实际 %d", updFail.code)
	}
	failOut := decodeJSON[gcpImportResultJSON](t, updFail.stdout)
	if failOut.OK || failOut.ErrorCode != "connection_test_failed" || failOut.Verification == nil || failOut.Verification.OK {
		t.Fatalf("更新失败 JSON 异常：%+v", failOut)
	}

	// 验证原可用配置未被破坏。
	getRes := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "get", "gcp-my-ci-proj")
	var got struct {
		Provider cloudProviderJSON `json:"provider"`
	}
	_ = json.Unmarshal([]byte(getRes.stdout), &got)
	if got.Provider.ClusterTag != "prod-v1" || got.Provider.MaxInstances != 6 {
		t.Fatalf("更新失败后原配置应完整保留，实际：%+v", got.Provider)
	}

	// 恢复远端可用后重试更新成功。
	rig.failCompute.Store(false)
	updOK := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v2", "--max-instances", "15", "--json")
	if updOK.code != exitOK {
		t.Fatalf("恢复后重试更新失败：code=%d stdout=%s", updOK.code, updOK.stdout)
	}
	okOut := decodeJSON[gcpImportResultJSON](t, updOK.stdout)
	if !okOut.OK || okOut.Action != "update" || okOut.Provider.ClusterTag != "prod-v2" || okOut.Provider.MaxInstances != 15 {
		t.Fatalf("更新成功后响应异常：%+v", okOut)
	}
}

func TestGCPImportServiceAccountKeyCompatibilityAndRedaction(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	// 1. 拒绝本机 ADC authorized_user 刷新令牌，且严禁泄露 refresh_token。
	const fakeRefresh = "1//0gSUPER_SECRET_REFRESH_TOKEN_NEVER_LEAK"
	adcJSON := fmt.Sprintf(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":%q}`, fakeRefresh)
	adcRes := runAppWithGcloud(t, rig.cfgPath, adcJSON, fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key", "--credentials-file", "-", "--json")
	if adcRes.code != exitError {
		t.Fatalf("ADC authorized_user 必须被拒绝，实际 code=%d", adcRes.code)
	}
	adcOut := decodeJSON[gcpImportResultJSON](t, adcRes.stdout)
	if adcOut.ErrorCode != "unsupported_credentials_type" {
		t.Fatalf("期望 unsupported_credentials_type，实际：%+v", adcOut)
	}
	if strings.Contains(adcRes.stdout+adcRes.stderr, fakeRefresh) {
		t.Fatal("输出或错误中泄露了 ADC refresh_token")
	}

	// 2. 兼容 service_account_key 模式导入与幂等重试（同密钥返回 unchanged，不轮换凭据）。
	saJSON, privPEM := makeTestServiceAccountJSON(t, "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com", "keyid1234567890")
	keyFile := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(keyFile, saJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	imp := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key",
		"--credentials-file", keyFile, "--name", "gcp-legacy-sa", "--json")
	if imp.code != exitOK {
		t.Fatalf("service_account_key 模式导入失败：code=%d stdout=%s stderr=%s", imp.code, imp.stdout, imp.stderr)
	}
	impOut := decodeJSON[gcpImportResultJSON](t, imp.stdout)
	if !impOut.OK || impOut.Action != "create" || impOut.Provider.AuthMode != gcp.AuthModeServiceAccountKey ||
		!impOut.Provider.HasCredentials || !strings.Contains(impOut.Provider.CredentialsHint, "key:keyid123") {
		t.Fatalf("service_account_key 导入响应异常：%+v", impOut)
	}

	retry := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key",
		"--credentials-file", keyFile, "--name", "gcp-legacy-sa", "--json")
	if retry.code != exitOK {
		t.Fatalf("重复导入失败：code=%d stdout=%s", retry.code, retry.stdout)
	}
	retryOut := decodeJSON[gcpImportResultJSON](t, retry.stdout)
	if retryOut.Action != "unchanged" {
		t.Fatalf("相同密钥重复导入应返回 unchanged（不轮换凭据），实际 action=%q diff=%+v", retryOut.Action, retryOut.Diff)
	}

	// 3. 验证全链路脱敏：stdout、stderr 与审计日志均不含私钥、访问令牌或 admin token。
	issuedTok, _ := rig.lastToken.Load().(string)
	combined := imp.stdout + imp.stderr + retry.stdout + retry.stderr
	for _, secret := range []string{privPEM, "BEGIN PRIVATE KEY", issuedTok, rig.adminToken} {
		if secret != "" && strings.Contains(combined, secret) {
			t.Fatalf("CLI 输出泄露敏感信息 %q", secret[:min(24, len(secret))])
		}
	}
	rows, err := rig.db.Query(t.Context(), `SELECT detail::text FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{privPEM, "BEGIN PRIVATE KEY", issuedTok, rig.adminToken} {
			if secret != "" && strings.Contains(detail, secret) {
				t.Fatalf("审计日志泄露敏感信息：%s", detail)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestGCPImportUsageErrorsAndNoSecretsInArgs(t *testing.T) {
	cfg := isolate(t)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"缺少 --from-gcloud", []string{"--json", "cloud", "gcp", "import"}},
		{"多余位置参数", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "extra-arg"}},
		{"wif_oidc 禁止 --credentials-file", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--credentials-file", "k.json"}},
		{"service_account_key 禁止 --wif-audience", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key", "--wif-audience", "a"}},
		{"非法 auth-mode", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "adc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runApp(t, cfg, "", tc.args...)
			if res.code != exitUsage {
				t.Fatalf("期望退出码 %d，实际 %d stdout=%s stderr=%s", exitUsage, res.code, res.stdout, res.stderr)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || out["ok"] != false || out["error_code"] != "usage_error" {
				t.Fatalf("用法错误 JSON 异常：%s", res.stdout)
			}
		})
	}

	// 验证 help 可发现。
	for _, args := range [][]string{
		{"cloud", "gcp", "--help"},
		{"cloud", "gcp", "import", "--help"},
	} {
		res := runApp(t, cfg, "", args...)
		if res.code != exitOK || !strings.Contains(res.stdout, "from-gcloud") {
			t.Fatalf("help 输出异常 (%v)：code=%d stdout=%s stderr=%s", args, res.code, res.stdout, res.stderr)
		}
	}
}

func TestGCPImportAmbiguitiesAPIsAndHumanOutput(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("多项目未设默认项目返回 ambiguous_project", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.cfgProject = ""
		fg.projects = []gcloudProject{
			{ProjectID: "proj-alpha", ProjectNumber: "111", LifecycleState: "ACTIVE"},
			{ProjectID: "proj-beta", ProjectNumber: "222", LifecycleState: "ACTIVE"},
		}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "ambiguous_project" || !slices.Contains(out.Candidates, "--project proj-alpha") || !slices.Contains(out.Candidates, "--project proj-beta") {
			t.Fatalf("ambiguous_project 响应异常：%+v", out)
		}
	})

	t.Run("同区域多子网返回 ambiguous_subnet", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.subnets = append(fg.subnets, gcloudSubnetwork{
			Name:     "ci-sub-2",
			Network:  "https://www.googleapis.com/compute/v1/projects/my-ci-proj/global/networks/ci-vpc",
			Region:   "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/asia-east1",
			SelfLink: "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/asia-east1/subnetworks/ci-sub-2",
		})
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "ambiguous_subnet" || len(out.Candidates) != 2 {
			t.Fatalf("ambiguous_subnet 响应异常：%+v", out)
		}
	})

	t.Run("缺少必需 API 返回 missing_apis", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.enabledAPIs = []string{"compute.googleapis.com"}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "missing_apis" || !strings.Contains(strings.Join(out.NextSteps, " "), "gcloud services enable") {
			t.Fatalf("missing_apis 响应异常：%+v", out)
		}
	})

	t.Run("显式传默认 Compute SA 被拒绝", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		res := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--service-account", "123456789012-compute@developer.gserviceaccount.com", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "default_service_account_forbidden" {
			t.Fatalf("期望 default_service_account_forbidden，实际：%+v", out)
		}
	})

	t.Run("人类可读输出与敏感信息脱敏函数", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		human := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run")
		if human.code != exitOK || !strings.Contains(human.stdout, "my-ci-proj") || !strings.Contains(human.stdout, "al***@example.com") {
			t.Fatalf("人类可读 dry-run 输出异常：code=%d stdout=%s stderr=%s", human.code, human.stdout, human.stderr)
		}
		redacted := redactGcloudText(`Bearer abc.def ya29.tok123 1//ref456 {"refresh_token":"sec"} -----BEGIN PRIVATE KEY-----abc-----END PRIVATE KEY-----`)
		for _, leaked := range []string{"abc.def", "ya29.tok123", "1//ref456", `"sec"`, "BEGIN PRIVATE KEY"} {
			if strings.Contains(redacted, leaked) {
				t.Fatalf("redactGcloudText 未脱敏 %q：%s", leaked, redacted)
			}
		}
	})
}

func TestGCPImportNetworkDiscoveryAndExplicitSubnetEdgeCases(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("无权列举网络且未显式指定时阻塞并记录 unverified，显式指定后放行", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.networksErr = errors.New("ERROR: PERMISSION_DENIED: 403 compute.networks.list")
		fg.subnetsErr = errors.New("ERROR: PERMISSION_DENIED: 403 compute.subnetworks.list")

		blocked := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, blocked.stdout)
		if blocked.code != exitError || out.ErrorCode != "network_discovery_failed" ||
			!hasPrereqStatus(out.Prerequisites, "gcp.network_discovery", prereqUnverified) {
			t.Fatalf("无权列举网络未显式指定时应阻塞并标 unverified：code=%d out=%+v", blocked.code, out)
		}

		explicit := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--network", "global/networks/ci-vpc", "--subnet", "regions/asia-east1/subnetworks/ci-sub", "--json")
		expOut := decodeJSON[gcpImportResultJSON](t, explicit.stdout)
		if explicit.code != exitOK || !expOut.OK || !hasPrereqStatus(expOut.Prerequisites, "gcp.network_discovery", prereqUnverified) {
			t.Fatalf("显式指定网络子网时应保留 unverified 并允许预览：code=%d out=%+v", explicit.code, expOut)
		}
	})

	t.Run("同项目不存在的完整子网路径报错，跨项目 Shared VPC 放行", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		typo := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--subnet", "regions/asia-east1/subnetworks/nonexistent-sub", "--json")
		typoOut := decodeJSON[gcpImportResultJSON](t, typo.stdout)
		if typo.code != exitError || typoOut.ErrorCode != "subnet_not_found" {
			t.Fatalf("不存在的同项目完整子网路径应报 subnet_not_found：code=%d out=%+v", typo.code, typoOut)
		}

		shared := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--network", "projects/host-net-proj/global/networks/shared-vpc",
			"--subnet", "projects/host-net-proj/regions/asia-east1/subnetworks/shared-sub", "--json")
		sharedOut := decodeJSON[gcpImportResultJSON](t, shared.stdout)
		if shared.code != exitOK || !sharedOut.OK ||
			sharedOut.Discovered.Subnetwork.Value != "projects/host-net-proj/regions/asia-east1/subnetworks/shared-sub" {
			t.Fatalf("跨项目 Shared VPC 子网应放行：code=%d out=%+v", shared.code, sharedOut)
		}
	})

	t.Run("裸子网名复用 --zone 推导的区域，非法 --zone 直接报错", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.subnets = append(fg.subnets, gcloudSubnetwork{
			Name:     "ci-sub",
			Network:  "https://www.googleapis.com/compute/v1/projects/my-ci-proj/global/networks/ci-vpc",
			Region:   "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/us-west1",
			SelfLink: "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/us-west1/subnetworks/ci-sub",
		})
		byZone := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--zone", "asia-east1-b", "--subnet", "ci-sub", "--json")
		byZoneOut := decodeJSON[gcpImportResultJSON](t, byZone.stdout)
		if byZone.code != exitOK || !byZoneOut.OK ||
			byZoneOut.Discovered.Subnetwork.Value != "regions/asia-east1/subnetworks/ci-sub" {
			t.Fatalf("--zone 应消歧同名裸子网：code=%d out=%+v", byZone.code, byZoneOut)
		}

		badZone := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--zone", "invalidzone", "--json")
		badOut := decodeJSON[gcpImportResultJSON](t, badZone.stdout)
		if badZone.code != exitError || badOut.ErrorCode != "invalid_zone" {
			t.Fatalf("非法 --zone 应报 invalid_zone：code=%d out=%+v", badZone.code, badOut)
		}
	})
}

func TestGCPImportOrgCustomRoleCrossProjectWIFCustomSubjectAndNextSteps(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("组织级自定义角色标为 unverified 而不硬阻塞", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.projIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    "organizations/99887766/roles/kilnComputeMinimal",
					Members: []string{"serviceAccount:kiln-autoscale@my-ci-proj.iam.gserviceaccount.com"},
				},
			},
		}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitOK || !out.OK || !hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("组织级自定义角色应标 unverified 而非阻塞：code=%d out=%+v", res.code, out)
		}
	})

	t.Run("显式 WIF Audience 同项目 ID 规范化与跨项目集中 WIF Pool 校验", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		sameProjID := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--wif-audience", "//iam.googleapis.com/projects/my-ci-proj/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc",
			"--json")
		sameOut := decodeJSON[gcpImportResultJSON](t, sameProjID.stdout)
		wantCanon := "//iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
		if sameProjID.code != exitOK || !sameOut.OK || sameOut.Discovered.WIFAudience.Value != wantCanon {
			t.Fatalf("同项目 ID 的 --wif-audience 应规范化为数字项目编号：code=%d out=%+v", sameProjID.code, sameOut)
		}

		const hubNum = "999888777666"
		hubAud := "//iam.googleapis.com/projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/providers/kiln-oidc"
		fg.wifByProject = map[string]map[string][]gcloudWIFProvider{
			hubNum: {
				"shared-pool": {{
					Name:  "projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/providers/kiln-oidc",
					State: "ACTIVE",
					OIDC: &struct {
						IssuerURI        string   `json:"issuerUri"`
						AllowedAudiences []string `json:"allowedAudiences"`
					}{IssuerURI: publicURL + "/oidc"},
				}},
			},
		}
		fg.saIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    wifRoleName,
					Members: []string{"principal://iam.googleapis.com/projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/subject/kiln:cloud:gcp:gcp-my-ci-proj"},
				},
			},
		}
		hubRes := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--wif-audience", hubAud, "--json")
		hubOut := decodeJSON[gcpImportResultJSON](t, hubRes.stdout)
		if hubRes.code != exitOK || !hubOut.OK || !hasPrereqStatus(hubOut.Prerequisites, "gcp.wif.provider", prereqOK) {
			t.Fatalf("跨项目集中 WIF Pool 应按 pool 项目号查询并通过：code=%d out=%+v", hubRes.code, hubOut)
		}
	})

	t.Run("组织或文件夹继承 Compute 角色时不硬拦截并交由远端探测验证", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.projIAMPolicy = &gcloudIAMPolicy{}

		dry := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
		if dry.code != exitOK || !dryOut.OK || !hasPrereqStatus(dryOut.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("继承角色在项目级无直绑时 dry-run 应标 unverified 而非阻塞：code=%d out=%+v", dry.code, dryOut)
		}

		applied := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud",
			"--name", "gcp-inherited-iam",
			"--wif-subject", "kiln:cloud:gcp:gcp-my-ci-proj", "--json")
		appOut := decodeJSON[gcpImportResultJSON](t, applied.stdout)
		if applied.code != exitOK || !appOut.OK || appOut.Verification == nil || !appOut.Verification.OK {
			t.Fatalf("继承角色经远端探测通过后应完成导入：code=%d out=%+v", applied.code, appOut)
		}
	})

	t.Run("自定义 wif_subject 幂等重跑保留原值且 dry-run next_steps 保留全部显式参数", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		const customSub = "custom:team:gcp-prod"
		fg.saIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    wifRoleName,
					Members: []string{"principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/kiln/subject/" + customSub},
				},
			},
		}
		dry := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--zone", "asia-east1-b", "--cluster-tag", "team-ci", "--max-instances", "9",
			"--wif-pool", "kiln", "--wif-provider", "kiln-oidc", "--wif-subject", customSub, "--json")
		dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
		if dry.code != exitOK || !dryOut.OK || len(dryOut.NextSteps) == 0 {
			t.Fatalf("dry-run 失败：code=%d out=%+v", dry.code, dryOut)
		}
		hint := dryOut.NextSteps[0]
		for _, flagPart := range []string{"--zone asia-east1-b", "--cluster-tag team-ci", "--max-instances 9", "--wif-pool kiln", "--wif-provider kiln-oidc", "--wif-subject " + customSub} {
			if !strings.Contains(hint, flagPart) {
				t.Fatalf("dry-run next_steps 缺少 %q：%s", flagPart, hint)
			}
		}

		created := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--wif-subject", customSub, "--json")
		if created.code != exitOK {
			t.Fatalf("创建自定义 subject 失败：code=%d stdout=%s", created.code, created.stdout)
		}

		// 不传 --wif-subject 重跑应自动保留已有 WIF 账号的自定义 subject 并返回 unchanged。
		rerun := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--json")
		rerunOut := decodeJSON[gcpImportResultJSON](t, rerun.stdout)
		if rerun.code != exitOK || !rerunOut.OK || rerunOut.Action != "unchanged" || rerunOut.Discovered.WIFSubject.Value != customSub {
			t.Fatalf("不传 --wif-subject 重跑应保留原值并返回 unchanged：code=%d out=%+v", rerun.code, rerunOut)
		}
	})
}
