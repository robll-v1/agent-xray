package tui

import (
	"fmt"
	"strings"

	"agent-xray/internal/ir"
)

const (
	LangZH = "zh"
	LangEN = "en"
)

// normalizeLang canonicalizes a language code, defaulting to Chinese ("zh").
func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "en", "en-us", "en_us", "english":
		return LangEN
	default:
		return LangZH
	}
}

func (m Model) isZH() bool {
	return m.lang != LangEN
}

func (m Model) tr(zh, en string) string {
	if m.isZH() {
		return zh
	}
	return en
}

// HealthBadgeLocalized renders a restrained semantic health label in the active UI language.
func (t Theme) HealthBadgeLocalized(h ir.HeadlineHealth, zh bool) string {
	if zh {
		switch h {
		case ir.HealthHealthy:
			return t.Healthy.Render("健康")
		case ir.HealthWarning:
			return t.SevWarning.Render("警告")
		case ir.HealthCritical:
			return t.SevCritical.Render("严重")
		default:
			return t.Muted.Render("未知")
		}
	}
	return t.HealthBadge(h)
}

// SeverityBadgeLocalized renders a crisp minimalist severity glyph (× / ! / ·).
func (t Theme) SeverityBadgeLocalized(s ir.Severity, _ bool) string {
	return t.SeverityBadge(s)
}

// ComparabilityBadgeLocalized renders an epistemic comparability indicator with canonical code in parens.
func (t Theme) ComparabilityBadgeLocalized(c ir.Comparability, zh bool) string {
	if !zh {
		return t.ComparabilityBadge(c)
	}
	switch c {
	case ir.ComparabilityExact:
		return t.Healthy.Render("精确") + " " + t.Muted.Render("(exact)")
	case ir.ComparabilityLowerBound:
		return t.SevWarning.Render("下界") + " " + t.Muted.Render("(lower_bound)")
	case ir.ComparabilityIncomparableGap:
		return t.LaneError.Render("不可比") + " " + t.Muted.Render("(incomparable_gap)")
	default:
		return t.Muted.Render("(" + string(c) + ")")
	}
}

func ruleShortName(id ir.DiagnosticRuleID, zh bool) string {
	if !zh {
		switch id {
		case ir.RuleCompactionThrashing:
			return "Compaction thrashing"
		case ir.RuleCacheBreakCascade:
			return "Cache break cascade"
		case ir.RuleLargeToolOutputAssassin:
			return "Large tool output"
		case ir.RuleDuplicateFileRead:
			return "Duplicate file read"
		case ir.RulePostCompactionAmnesiaReread:
			return "Post-compaction reread"
		case ir.RuleRepeatedIdenticalCommand:
			return "Repeated command"
		case ir.RulePatchSpiral:
			return "Patch spiral"
		case ir.RuleRetryStorm:
			return "Retry storm"
		default:
			return string(id)
		}
	}
	switch id {
	case ir.RuleCompactionThrashing:
		return "压缩抖动"
	case ir.RuleCacheBreakCascade:
		return "缓存级联断裂"
	case ir.RuleLargeToolOutputAssassin:
		return "大输出刺客"
	case ir.RuleDuplicateFileRead:
		return "重复读文件"
	case ir.RulePostCompactionAmnesiaReread:
		return "压缩后失忆重读"
	case ir.RuleRepeatedIdenticalCommand:
		return "重复执行命令"
	case ir.RulePatchSpiral:
		return "补丁螺旋"
	case ir.RuleRetryStorm:
		return "重试风暴"
	default:
		return string(id)
	}
}

// ruleDisplayName formats a diagnostic rule with localized display name + canonical (RuleID) in parens.
func ruleDisplayName(id ir.DiagnosticRuleID, zh bool) string {
	name := ruleShortName(id, zh)
	if name == string(id) {
		return "(" + string(id) + ")"
	}
	return fmt.Sprintf("%s (%s)", name, string(id))
}

func diffMetricLabel(row ir.DiffMetricRow, zh bool) string {
	if !zh {
		return row.Label
	}
	switch row.Key {
	case "wall_duration_ms":
		return "总耗时"
	case "summed_work_ms":
		return "累计工作耗时"
	case "peak_overlap":
		return "峰值并发度"
	case "round_count":
		return "模型轮次"
	case "retry_rounds":
		return "重试轮次"
	case "billed_input_tokens":
		return "计费输入"
	case "fresh_input_tokens":
		return "新鲜输入"
	case "cache_read_tokens":
		return "缓存命中读"
	case "cache_creation_tokens":
		return "缓存写入"
	case "output_tokens":
		return "模型输出"
	case "reasoning_tokens":
		return "思考输出"
	case "cache_hit_rate":
		return "缓存命中率"
	case "peak_context_tokens":
		return "峰值上下文"
	case "compactions":
		return "压缩次数"
	case "cache_breaks":
		return "缓存断裂"
	case "tool_calls":
		return "工具调用"
	case "tool_error_rate":
		return "工具错误率"
	case "tool_output_bytes":
		return "工具输出体积"
	case "critical_findings":
		return "严重问题"
	case "warning_findings":
		return "警告问题"
	default:
		return row.Label
	}
}

func toolCategoryLabel(cat ir.ToolCategory, zh bool) string {
	if !zh {
		return string(cat)
	}
	switch cat {
	case ir.ToolRead:
		return "读取"
	case ir.ToolWriteEdit:
		return "编辑"
	case ir.ToolShell:
		return "命令"
	case ir.ToolSearch:
		return "搜索"
	case ir.ToolWeb:
		return "网页"
	case ir.ToolSubagent:
		return "子代理"
	case ir.ToolMCP:
		return "mcp"
	default:
		return "其他"
	}
}

func alignModeLabel(mode string, zh bool) string {
	if !zh {
		if mode == "" {
			return "progress"
		}
		return mode
	}
	if mode == "round" {
		return "按轮次"
	}
	return "按进度"
}

func formatCoverageGapBannerLocalized(gaps []ir.CoverageGap, zh bool) string {
	seen := make(map[ir.CoverageGapCode]struct{}, len(gaps))
	codes := make([]string, 0, len(gaps))
	for _, g := range gaps {
		if _, ok := seen[g.Code]; ok {
			continue
		}
		seen[g.Code] = struct{}{}
		codes = append(codes, string(g.Code))
	}
	maxShow := 3
	if zh {
		if len(codes) <= maxShow {
			return fmt.Sprintf("注：缺口 %s", strings.Join(codes, ", "))
		}
		return fmt.Sprintf("注：缺口 %s 等 +%d 项", strings.Join(codes[:maxShow], ", "), len(codes)-maxShow)
	}
	if len(codes) <= maxShow {
		return fmt.Sprintf("note: gaps %s", strings.Join(codes, ", "))
	}
	return fmt.Sprintf("note: gaps %s +%d more", strings.Join(codes[:maxShow], ", "), len(codes)-maxShow)
}

func severityVerdictPrefix(s ir.Severity, zh bool) string {
	if zh {
		switch s {
		case ir.SeverityCritical:
			return "× 严重: "
		case ir.SeverityWarning:
			return "! 警告: "
		default:
			return "· 提示: "
		}
	}
	switch s {
	case ir.SeverityCritical:
		return "× Critical: "
	case ir.SeverityWarning:
		return "! Warning: "
	default:
		return "· Info: "
	}
}
