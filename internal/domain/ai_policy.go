package domain

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// AutomationPolicy describes ownership without exposing model configuration to core.
type AutomationPolicy struct {
	Enabled                               bool
	ConversationIDs, PeerIDs, ExcludedIDs []string
	TitlePattern, ScopeMode               string
}

type AutomationMatcher struct {
	policy AutomationPolicy
	title  *regexp.Regexp
}

func CompileAutomationPolicy(p AutomationPolicy) (*AutomationMatcher, error) {
	m := &AutomationMatcher{policy: p}
	m.policy.ConversationIDs = slices.Clone(p.ConversationIDs)
	m.policy.PeerIDs = slices.Clone(p.PeerIDs)
	m.policy.ExcludedIDs = slices.Clone(p.ExcludedIDs)
	if len(p.TitlePattern) > 1000 {
		return nil, errors.New("会话标题正则过长")
	}
	if p.TitlePattern != "" {
		var err error
		m.title, err = regexp.Compile(p.TitlePattern)
		if err != nil {
			return nil, errors.New("会话标题正则无效")
		}
	}
	switch p.ScopeMode {
	case "", "contacts", "title", "either", "both":
	default:
		return nil, errors.New("会话筛选方式无效")
	}
	return m, nil
}

func (m *AutomationMatcher) Matches(id, peer, title string) bool {
	if m == nil || !m.policy.Enabled || slices.Contains(m.policy.ExcludedIDs, id) {
		return false
	}
	contact := slices.Contains(m.policy.ConversationIDs, id) || slices.Contains(m.policy.PeerIDs, peer)
	matchesTitle := m.title != nil && m.title.MatchString(title)
	switch m.policy.ScopeMode {
	case "contacts":
		return contact
	case "title":
		return matchesTitle
	case "both":
		return contact && matchesTitle
	default:
		return contact || matchesTitle
	}
}

func (c AIConfig) AutomationPolicy() AutomationPolicy {
	return AutomationPolicy{Enabled: c.Enabled, ConversationIDs: c.ConversationIDs, PeerIDs: c.PeerIDs, ExcludedIDs: c.PausedConversationIDs, TitlePattern: c.TitlePattern, ScopeMode: c.ScopeMode}
}

// EffectiveModel preserves compatibility with the original single-provider configuration.
func (c AIConfig) EffectiveModel() AIConfig {
	if len(c.Providers) == 0 {
		return c
	}
	c.Endpoint, c.Model, c.KeyEnv = "", "", ""
	for _, p := range c.Providers {
		if p.ID == c.DefaultProviderID {
			c.Endpoint, c.Model, c.KeyEnv = p.Endpoint, p.Model, p.KeyEnv
			break
		}
	}
	return c
}

type AITrigger struct {
	Mode                    string
	Values                  []string
	MatchAll, CaseSensitive bool
}

type AITriggerMatcher struct {
	rule     AITrigger
	patterns []*regexp.Regexp
}

func CompileAITrigger(rule AITrigger, legacyPrefix string) (*AITriggerMatcher, error) {
	if rule.Mode == "" {
		rule.Mode = "all"
		if legacyPrefix != "" {
			rule.Mode = "prefix"
			rule.Values = []string{legacyPrefix}
			rule.CaseSensitive = true
		}
	}
	m := &AITriggerMatcher{rule: rule}
	switch rule.Mode {
	case "all":
		return m, nil
	case "prefix", "contains", "exact", "regex":
	default:
		return nil, errors.New("触发方式无效")
	}
	if len(rule.Values) == 0 || len(rule.Values) > 32 {
		return nil, errors.New("请填写 1 至 32 个触发规则")
	}
	for _, v := range rule.Values {
		if strings.TrimSpace(v) == "" || len(v) > 1000 {
			return nil, errors.New("触发规则为空或过长")
		}
		if rule.Mode == "regex" {
			pattern := v
			if !rule.CaseSensitive {
				pattern = "(?i)" + pattern
			}
			r, err := regexp.Compile(pattern)
			if err != nil {
				return nil, errors.New("触发正则无效")
			}
			m.patterns = append(m.patterns, r)
		}
	}
	return m, nil
}

func (m *AITriggerMatcher) Matches(text string) bool {
	if m == nil {
		return false
	}
	if m.rule.Mode == "all" {
		return true
	}
	text = strings.TrimSpace(text)
	if !m.rule.CaseSensitive && m.rule.Mode != "regex" {
		text = strings.ToLower(text)
	}
	for i, v := range m.rule.Values {
		if !m.rule.CaseSensitive {
			v = strings.ToLower(v)
		}
		hit := false
		switch m.rule.Mode {
		case "prefix":
			hit = strings.HasPrefix(text, v)
		case "contains":
			hit = strings.Contains(text, v)
		case "exact":
			hit = text == v
		case "regex":
			hit = m.patterns[i].MatchString(text)
		}
		if hit && !m.rule.MatchAll {
			return true
		}
		if !hit && m.rule.MatchAll {
			return false
		}
	}
	return m.rule.MatchAll
}
