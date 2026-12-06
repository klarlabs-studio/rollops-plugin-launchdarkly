package launchdarkly

import (
	"encoding/json"
	"testing"
)

func TestReviewedRollout(t *testing.T) {
	const variations = `[{"value":false},{"value":true}]`
	const weighted = `"offVariation":0,"on":true,"fallthrough":{"rollout":{"variations":[{"variation":1,"weight":25000},{"variation":0,"weight":75000}]}}`

	for _, tc := range []struct {
		name           string
		variations     string
		fields         string
		want           int
		wantOn         bool
		wantTrueBucket int
		invalid        bool
	}{
		{name: "true variation need not have index zero", variations: variations, fields: weighted, want: 25, wantOn: true},
		{name: "disabled preserves configured percentage", variations: variations, fields: `"offVariation":0,"on":false,"fallthrough":{"rollout":{"variations":[{"variation":0,"weight":30000},{"variation":1,"weight":70000}]}}`, want: 70, wantTrueBucket: 1},
		{name: "nonboolean variation", variations: `[{"value":"false"},{"value":true}]`, fields: weighted, invalid: true},
		{name: "missing off variation", variations: variations, fields: `"on":true,"fallthrough":{"rollout":{"variations":[{"variation":1,"weight":25000},{"variation":0,"weight":75000}]}}`, invalid: true},
		{name: "targeting rule", variations: variations, fields: weighted + `,"rules":[{}]`, invalid: true},
		{name: "individual context", variations: variations, fields: weighted + `,"contextTargets":[{}]`, invalid: true},
		{name: "prerequisite", variations: variations, fields: weighted + `,"prerequisites":[{}]`, invalid: true},
		{name: "fixed variation", variations: variations, fields: `"offVariation":0,"on":true,"fallthrough":{"variation":1}`, invalid: true},
		{name: "fractional percent", variations: variations, fields: `"offVariation":0,"on":true,"fallthrough":{"rollout":{"variations":[{"variation":1,"weight":25001},{"variation":0,"weight":74999}]}}`, invalid: true},
		{name: "experiment", variations: variations, fields: `"offVariation":0,"on":true,"fallthrough":{"rollout":{"kind":"experiment","variations":[{"variation":1,"weight":25000},{"variation":0,"weight":75000}]}}`, invalid: true},
		{name: "progressive schedule", variations: variations, fields: `"offVariation":0,"on":true,"fallthrough":{"rollout":{"kind":"progressive","variations":[{"variation":1,"weight":25000},{"variation":0,"weight":75000}]}}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state probeState
			payload := `{"kind":"boolean","_version":41,"variations":` + tc.variations +
				`,"environments":{"canary":{` + tc.fields + `}}}`
			if err := json.Unmarshal([]byte(payload), &state); err != nil {
				if !tc.invalid {
					t.Fatal(err)
				}
				return
			}
			rollout, err := state.reviewedRollout("canary")
			if (err != nil) != tc.invalid {
				t.Fatalf("read rollout: %v", err)
			}
			want := reviewedRollout{on: tc.wantOn, percentage: tc.want, trueBucket: tc.wantTrueBucket}
			if !tc.invalid && rollout != want {
				t.Fatalf("rollout %+v, want %+v", rollout, want)
			}
		})
	}
}
