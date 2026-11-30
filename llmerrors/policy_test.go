package llmerrors

import (
	"errors"
	"testing"
)

func TestNormalizeAndDecide(t *testing.T) {
	rules, err := Normalize([]Rule{
		{Status: "5XX", Action: ActionFailover},
		{Status: "502", Action: ActionRetry, Hard: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := Decide(rules, errors.New("openai: status 502: unavailable")); !got.Found || got.Action != ActionRetry || !got.Hard {
		t.Fatalf("exact decision=%+v", got)
	}
	if got := Decide(rules, errors.New("anthropic: status 503: overloaded")); !got.Found || got.Action != ActionFailover {
		t.Fatalf("family decision=%+v", got)
	}
}

func TestNormalizeRejectsInvalidAndDuplicateRules(t *testing.T) {
	for _, rules := range [][]Rule{
		{{Status: "99", Action: ActionRetry}},
		{{Status: "402", Action: "again"}},
		{{Status: "402", Action: ActionRetry}, {Status: "402", Action: ActionReject}},
	} {
		if _, err := Normalize(rules); err == nil {
			t.Fatalf("rules %+v should have been rejected", rules)
		}
	}
}

func TestResolveOverlaysProfileOnGlobal(t *testing.T) {
	global := []Rule{
		{Status: "402", Action: ActionFailover, Hard: true},
		{Status: "5xx", Action: ActionFailover},
	}
	// Empty profile inherits global unchanged.
	if got := Resolve(nil, global); len(got) != 2 {
		t.Fatalf("empty profile should inherit global, got %+v", got)
	}
	// Profile 402 overrides global 402; the global 5xx it doesn't touch is kept.
	profile := []Rule{{Status: "402", Action: ActionRetry, Hard: false}}
	got := Resolve(profile, global)
	d := Decide(got, errors.New("status 402: no credit on this key"))
	if !d.Found || d.Action != ActionRetry || d.Hard {
		t.Fatalf("profile 402 should override global: %+v", d)
	}
	if d := Decide(got, errors.New("status 503: overloaded")); !d.Found || d.Action != ActionFailover {
		t.Fatalf("untouched global 5xx should survive overlay: %+v", d)
	}
}
