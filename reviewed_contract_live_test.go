package launchdarkly

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const probeProperty = "rollops.protocol-probe"

type probeState struct {
	Kind       string `json:"kind"`
	Version    int64  `json:"_version"`
	Variations []struct {
		Value *bool `json:"value"`
	} `json:"variations"`
	Environments map[string]probeEnvironment `json:"environments"`
	Properties   map[string]probeMetadata    `json:"customProperties"`
}

type probeEnvironment struct {
	On             *bool             `json:"on"`
	Archived       bool              `json:"archived"`
	OffVariation   *int              `json:"offVariation"`
	Rules          []json.RawMessage `json:"rules,omitempty"`
	Prerequisites  []json.RawMessage `json:"prerequisites,omitempty"`
	Targets        []json.RawMessage `json:"targets,omitempty"`
	ContextTargets []json.RawMessage `json:"contextTargets,omitempty"`
	Fallthrough    struct {
		Variation *int `json:"variation,omitempty"`
		Rollout   *struct {
			Kind       string `json:"kind,omitempty"`
			Variations []struct {
				Variation *int `json:"variation"`
				Weight    *int `json:"weight"`
			} `json:"variations"`
		} `json:"rollout,omitempty"`
	} `json:"fallthrough"`
}

type reviewedRollout struct {
	on         bool
	percentage int
	trueBucket int
}

func (s probeState) reviewedRollout(key string) (reviewedRollout, error) {
	env, ok := s.Environments[key]
	if !ok || s.Kind != "boolean" || s.Version <= 0 || env.On == nil || env.Archived ||
		len(env.Rules)+len(env.Prerequisites)+len(env.Targets)+len(env.ContextTargets) != 0 {
		return reviewedRollout{}, errors.New("require an unarchived, untargeted boolean flag environment")
	}
	if len(s.Variations) != 2 || s.Variations[0].Value == nil || s.Variations[1].Value == nil ||
		*s.Variations[0].Value == *s.Variations[1].Value {
		return reviewedRollout{}, errors.New("require exactly one true and one false variation")
	}
	trueVariation := 0
	if *s.Variations[1].Value {
		trueVariation = 1
	}
	if env.OffVariation == nil || *env.OffVariation != 1-trueVariation {
		return reviewedRollout{}, errors.New("require the false variation when disabled")
	}
	rollout := env.Fallthrough.Rollout
	if env.Fallthrough.Variation != nil || rollout == nil || (rollout.Kind != "" && rollout.Kind != "rollout") ||
		len(rollout.Variations) != 2 {
		return reviewedRollout{}, errors.New("require a two-bucket percentage fallthrough")
	}
	a, b := rollout.Variations[0], rollout.Variations[1]
	if a.Variation == nil || b.Variation == nil || *a.Variation < 0 || *a.Variation > 1 || *b.Variation != 1-*a.Variation ||
		a.Weight == nil || b.Weight == nil || *a.Weight < 0 || *a.Weight > 100000 || *b.Weight != 100000-*a.Weight ||
		*a.Weight%1000 != 0 {
		return reviewedRollout{}, errors.New("require complementary whole-percentage buckets for both boolean variations")
	}
	if *a.Variation == trueVariation {
		return reviewedRollout{on: *env.On, percentage: *a.Weight / 1000, trueBucket: 0}, nil
	}
	return reviewedRollout{on: *env.On, percentage: *b.Weight / 1000, trueBucket: 1}, nil
}

type probeMetadata struct {
	Name  string   `json:"name"`
	Value []string `json:"value"`
}

type probeOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// TestLiveReviewedPatch uses an explicitly selected, disposable boolean flag.
// The flag needs two boolean variations, a percentage fallthrough, and no
// active application consumers, targeting, prerequisites, or approval rules. It
// retains probe metadata so a later API read can verify committed receipts.
func TestLiveReviewedPatch(t *testing.T) {
	flag := os.Getenv("LAUNCHDARKLY_REVIEWED_TEST_FLAG")
	env := os.Getenv("LAUNCHDARKLY_REVIEWED_TEST_ENV")
	if flag == "" && env == "" {
		t.Skip("set LAUNCHDARKLY_REVIEWED_TEST_FLAG and LAUNCHDARKLY_REVIEWED_TEST_ENV for a disposable flag")
	}
	if !strings.HasPrefix(flag, "rollops-probe-") || env == "" {
		t.Fatal("a disposable flag with the rollops-probe- prefix and its environment are required")
	}
	provider := FromEnv()
	if provider.Token == "" {
		t.Fatal("LaunchDarkly credentials are required for the disposable flag")
	}
	origin, err := url.Parse(provider.BaseURL)
	if err != nil || origin.Scheme != "https" || origin.User != nil ||
		(origin.Host != "app.launchdarkly.com" && origin.Host != "app.eu.launchdarkly.com") ||
		(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
		t.Fatal("use a LaunchDarkly API origin")
	}
	endpoint := "https://" + origin.Host + "/api/v2/flags/" + url.PathEscape(provider.project()) + "/" + url.PathEscape(flag)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	runReviewedPatchProbe(t, client, endpoint, provider.Token, env)
}

func runReviewedPatchProbe(t *testing.T, client *http.Client, endpoint, token, env string) {
	t.Helper()
	read := func() (probeState, reviewedRollout) {
		t.Helper()
		status, state, err := probeRequest(t, client, token, http.MethodGet, endpoint, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("read disposable flag: HTTP %d, error %v", status, err)
		}
		rollout, err := state.reviewedRollout(env)
		if err != nil {
			t.Fatalf("unsupported disposable flag: %v", err)
		}
		return state, rollout
	}
	initial, initialRollout := read()
	desired := initialRollout
	desired.on = !initialRollout.on
	desired.percentage = (initialRollout.percentage + 1) % 101
	firstReceipt := fmt.Sprintf("first-%d", initial.Version)
	secondReceipt := fmt.Sprintf("second-%d", initial.Version)
	envPath := "/environments/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(env)

	patch := func(client *http.Client, endpoint, versionPath string, before probeState, value reviewedRollout, receipt string) (int, probeState, error) {
		property := probeMetadata{Name: "Rollops protocol probe", Value: append(slices.Clone(before.Properties[probeProperty].Value), receipt)}
		metadata := probeOperation{Op: "add", Path: "/customProperties/" + probeProperty, Value: property}
		if before.Properties == nil {
			metadata = probeOperation{Op: "add", Path: "/customProperties", Value: map[string]probeMetadata{probeProperty: property}}
		}
		weights := envPath + "/fallthrough/rollout/variations"
		ops := []probeOperation{
			{Op: "test", Path: versionPath, Value: before.Version},
			{Op: "replace", Path: envPath + "/on", Value: value.on},
			{Op: "replace", Path: fmt.Sprintf("%s/%d/weight", weights, value.trueBucket), Value: value.percentage * 1000},
			{Op: "replace", Path: fmt.Sprintf("%s/%d/weight", weights, 1-value.trueBucket), Value: (100 - value.percentage) * 1000},
			metadata,
		}
		return probeRequest(t, client, token, http.MethodPatch, endpoint, ops)
	}
	versionPath := ""
	for _, candidate := range []string{"/_version", "/version"} {
		status, _, err := patch(client, endpoint+"?dryRun=true", candidate, initial, desired, firstReceipt)
		if err != nil {
			t.Fatal(err)
		}
		if status == http.StatusOK {
			versionPath = candidate
			break
		}
	}
	if versionPath == "" {
		t.Fatal("neither flag version path was accepted for a combined flag and metadata patch")
	}
	if afterDryRun, afterRollout := read(); afterDryRun.Version != initial.Version ||
		afterRollout != initialRollout ||
		!slices.Equal(afterDryRun.Properties[probeProperty].Value, initial.Properties[probeProperty].Value) {
		t.Fatal("dry-run patch changed the flag or receipt")
	}
	t.Logf("conditional version path: %s", versionPath)

	type patchResult struct {
		status int
		err    error
	}
	start := make(chan struct{})
	done := make(chan patchResult, 2)
	for _, receipt := range []string{firstReceipt, secondReceipt} {
		go func(receipt string) {
			<-start
			status, _, err := patch(client, endpoint, versionPath, initial, desired, receipt)
			done <- patchResult{status: status, err: err}
		}(receipt)
	}
	close(start)
	a, b := <-done, <-done
	if a.status != http.StatusOK {
		a, b = b, a
	}
	if a.err != nil || b.err != nil || a.status != http.StatusOK || !probeConflict(b.status) {
		t.Fatalf("expected one commit for same-revision writers: HTTP %d and %d, errors %v and %v",
			a.status, b.status, a.err, b.err)
	}
	committed, committedRollout := read()
	receipt := committed.Properties[probeProperty].Value
	if committed.Version != initial.Version+1 || committedRollout != desired ||
		len(receipt) != len(initial.Properties[probeProperty].Value)+1 ||
		!slices.Equal(receipt[:len(receipt)-1], initial.Properties[probeProperty].Value) ||
		(receipt[len(receipt)-1] != firstReceipt && receipt[len(receipt)-1] != secondReceipt) {
		t.Fatal("the winner did not commit flag, next revision and receipt together")
	}

	status, _, err := patch(client, endpoint, versionPath, initial, initialRollout, "stale")
	if err != nil || !probeConflict(status) {
		t.Fatalf("stale revision: HTTP %d, error %v", status, err)
	}
	afterStale, afterStaleRollout := read()
	if afterStale.Version != committed.Version || afterStaleRollout != desired ||
		!slices.Equal(afterStale.Properties[probeProperty].Value, receipt) {
		t.Fatal("the stale update changed the flag or receipt")
	}

	restoreReceipt := fmt.Sprintf("restore-%d", committed.Version)
	losingClient := *client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	lostResponse := false
	losingClient.Transport = probeTransport(func(req *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(req)
		if err != nil || response.StatusCode != http.StatusOK {
			return response, err
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		lostResponse = true
		return nil, errors.New("simulated lost response")
	})
	status, _, err = patch(&losingClient, endpoint, versionPath, committed, initialRollout, restoreReceipt)
	if !lostResponse || err == nil || status != 0 {
		t.Fatalf("restore with a lost response: HTTP %d, error %v", status, err)
	}

	restored, restoredRollout := read()
	if restored.Version != committed.Version+1 || restoredRollout != initialRollout ||
		!slices.Equal(restored.Properties[probeProperty].Value, append(slices.Clone(receipt), restoreReceipt)) {
		t.Fatal("reading after a lost response did not recover the restore receipt and the earlier receipt")
	}
	status, _, err = patch(client, endpoint, versionPath, committed, initialRollout, restoreReceipt)
	if err != nil || !probeConflict(status) {
		t.Fatalf("reissuing the committed restore patch: HTTP %d, error %v", status, err)
	}
	if replay, replayRollout := read(); replay.Version != restored.Version ||
		replayRollout != restoredRollout ||
		!slices.Equal(replay.Properties[probeProperty].Value, restored.Properties[probeProperty].Value) {
		t.Fatal("reissuing the patch changed the flag or receipts")
	}
}

func probeConflict(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusConflict || status == http.StatusPreconditionFailed
}

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func probeRequest(t *testing.T, client *http.Client, token, method, endpoint string, ops []probeOperation) (int, probeState, error) {
	var state probeState
	var body []byte
	if ops != nil {
		var err error
		body, err = json.Marshal(map[string]any{"patch": ops})
		if err != nil {
			return 0, state, fmt.Errorf("encode probe patch")
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, state, fmt.Errorf("construct probe request")
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("LD-API-Version", "20240415")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, state, fmt.Errorf("send probe request")
	}
	defer func() { _ = resp.Body.Close() }()
	if method == http.MethodGet && resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&state) != nil {
		return resp.StatusCode, state, fmt.Errorf("decode flag response")
	}
	return resp.StatusCode, state, nil
}

func TestReviewedPatchProbe(t *testing.T) {
	const env = "probe-stage"
	var state probeState
	if err := json.Unmarshal([]byte(`{"kind":"boolean","_version":41,
 "variations":[{"value":false},{"value":true}],
 "environments":{"probe-stage":{"on":false,"offVariation":0,"fallthrough":{"rollout":{"variations":[
   {"variation":0,"weight":75000},{"variation":1,"weight":25000}]}}}},"customProperties":{
   "rollops.protocol-probe":{"name":"Rollops protocol probe","value":["previous"]},
   "other":{"name":"Other","value":["preserve"]}}}`), &state); err != nil {
		t.Fatal(err)
	}
	var mutex sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		if r.Header.Get("Authorization") != "fixture" || r.Header.Get("LD-API-Version") != "20240415" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(state)
		case http.MethodPatch:
			var request struct {
				Patch []struct {
					Op    string          `json:"op"`
					Path  string          `json:"path"`
					Value json.RawMessage `json:"value"`
				} `json:"patch"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Patch) != 5 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			match, exposure, trueWeight, falseWeight, metadata := request.Patch[0], request.Patch[1], request.Patch[2], request.Patch[3], request.Patch[4]
			if match.Op != "test" || match.Path != "/version" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var revision int64
			var on bool
			var marker probeMetadata
			var trueBucketWeight, falseBucketWeight int
			bucketPath := "/environments/" + env + "/fallthrough/rollout/variations"
			if json.Unmarshal(match.Value, &revision) != nil ||
				exposure.Op != "replace" || exposure.Path != "/environments/"+env+"/on" ||
				json.Unmarshal(exposure.Value, &on) != nil ||
				trueWeight.Op != "replace" || trueWeight.Path != bucketPath+"/1/weight" ||
				falseWeight.Op != "replace" || falseWeight.Path != bucketPath+"/0/weight" ||
				json.Unmarshal(trueWeight.Value, &trueBucketWeight) != nil ||
				json.Unmarshal(falseWeight.Value, &falseBucketWeight) != nil ||
				trueBucketWeight < 0 || trueBucketWeight > 100000 || falseBucketWeight != 100000-trueBucketWeight ||
				metadata.Op != "add" || metadata.Path != "/customProperties/"+probeProperty ||
				json.Unmarshal(metadata.Value, &marker) != nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			if state.Version != revision {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if r.URL.Query().Get("dryRun") != "true" {
				state.Version++
				environment := state.Environments[env]
				environment.On = &on
				environment.Fallthrough.Rollout.Variations[1].Weight = &trueBucketWeight
				environment.Fallthrough.Rollout.Variations[0].Weight = &falseBucketWeight
				state.Environments[env] = environment
				state.Properties[probeProperty] = marker
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	runReviewedPatchProbe(t, server.Client(), server.URL, "fixture", env)
	mutex.Lock()
	defer mutex.Unlock()
	if !slices.Equal(state.Properties["other"].Value, []string{"preserve"}) {
		t.Fatal("probe changed unrelated metadata")
	}
}
