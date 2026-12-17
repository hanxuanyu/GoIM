package domain

import "testing"

func TestAutomationScopeCombinationsAndPause(t *testing.T) {
	for _, mode := range []string{"contacts", "title", "either", "both"} {
		matcher, err := CompileAutomationPolicy(AutomationPolicy{Enabled: true, PeerIDs: []string{"selected"}, TitlePattern: "^Support", ScopeMode: mode, ExcludedIDs: []string{"paused"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			peer, title         string
			contact, titleMatch bool
		}{{"selected", "Support", true, true}, {"selected", "Other", true, false}, {"other", "Support", false, true}, {"other", "Other", false, false}} {
			expected := false
			switch mode {
			case "contacts":
				expected = test.contact
			case "title":
				expected = test.titleMatch
			case "either":
				expected = test.contact || test.titleMatch
			case "both":
				expected = test.contact && test.titleMatch
			}
			if matcher.Matches("active", test.peer, test.title) != expected {
				t.Fatal(mode, test)
			}
			if matcher.Matches("paused", test.peer, test.title) {
				t.Fatal("paused chat still owned")
			}
		}
	}
	if _, err := CompileAutomationPolicy(AutomationPolicy{TitlePattern: "["}); err == nil {
		t.Fatal("invalid regex accepted")
	}
}

func TestAITriggerModes(t *testing.T) {
	for _, test := range []struct {
		rule AITrigger
		text string
		want bool
	}{
		{AITrigger{Mode: "all"}, "hello", true},
		{AITrigger{Mode: "prefix", Values: []string{"/ai", "@bot"}}, " /AI hello ", true},
		{AITrigger{Mode: "prefix", Values: []string{"/ai"}, CaseSensitive: true}, "/AI hello", false},
		{AITrigger{Mode: "contains", Values: []string{"report", "today"}, MatchAll: true}, "Today's REPORT", true},
		{AITrigger{Mode: "contains", Values: []string{"report", "today"}, MatchAll: true}, "report", false},
		{AITrigger{Mode: "exact", Values: []string{"hello"}}, "hello there", false},
		{AITrigger{Mode: "exact", Values: []string{"hello"}}, " HELLO ", true},
		{AITrigger{Mode: "regex", Values: []string{"^分析.+报表$"}}, "分析销售报表", true},
		{AITrigger{Mode: "regex", Values: []string{"^help$"}}, "HELP", true},
	} {
		matcher, err := CompileAITrigger(test.rule, "")
		if err != nil {
			t.Fatal(err)
		}
		if matcher.Matches(test.text) != test.want {
			t.Fatal(test)
		}
	}
	for _, rule := range []AITrigger{{Mode: "unknown"}, {Mode: "prefix"}, {Mode: "regex", Values: []string{"["}}} {
		if _, err := CompileAITrigger(rule, ""); err == nil {
			t.Fatal("invalid trigger accepted")
		}
	}
	legacy, _ := CompileAITrigger(AITrigger{}, "/ai ")
	if !legacy.Matches("/ai hello") || legacy.Matches("/AI hello") {
		t.Fatal("legacy prefix behavior lost")
	}
}
