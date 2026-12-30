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

func hasPrereqStatus(checks []gcpImportPrereqCheck, name, status string) bool {
	for _, p := range checks {
		if p.Name == name && p.Status == status {
			return true
		}
	}
	return false
}
