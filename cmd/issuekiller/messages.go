package main

import (
	"fmt"
	"strings"
	"unicode"
)

// Scaffolding text around the agent's own prose (headings, hints, footers) is
// translated here. The agent writes in the language chosen by config.language;
// the daemon's own fixed comments follow the same choice, falling back to
// English for languages without a catalog.
var scaffoldZH = map[string]string{
	"plan.title":     "### 🤖 修复计划",
	"plan.footer":    "🤖 由 [issuekiller](%s) 生成 · 回复 `@%s lgtm` / `@%s continue`，或给这条评论加 👍 继续。",
	"plan.truncated": "…(截断)",

	"common.screenshots": "## 截图",
	"common.shot_before": "%s（改动前）",
	"common.shot_after":  "%s（改动后）",
	"common.ui_note":     "## UI 验证",
	"common.no_ui":       "未涉及 UI 改动，无截图。",
	"common.ui_missing":  "⚠️ 本次改动涉及 UI，但没有产出 before/after 截图。",
	"common.ci_running":  "CI 正在运行；失败或卡住我会自动修复，通过后再提示合并。",

	"checks.pass":         "✅ 检查通过（%d 项）",
	"checks.fail":         "❌ 检查未通过（%d/%d 项）",
	"checks_failed.title": "### 🤖 检查未通过，已停止",
	"checks_failed.hint":  "worktree 保留在 `%s`。修复后回复 `@%s continue` 重跑。",

	"revise.title":           "### 🤖 已按评论更新 %s",
	"revise.default_summary": "改动已推送到原分支。",

	"implement.done.title": "### 🤖 实现完成：%s",

	"implement.pr.agent_note": "本条由自动化 agent 提交，不是人类。",
	"implement.pr.summary":    "## 变更",
	"implement.pr.changes":    "### 改动",
	"implement.pr.commits":    "## 提交",
	"implement.pr.checks":     "## 检查",
	"implement.pr.tests":      "## 功能验证",

	"implement.self_review.title":            "## 自检",
	"implement.self_review.clean":            "✅ 开 PR 前自检没有发现问题。",
	"implement.self_review.missing":          "⚠️ 自检没有产出可解析的 `review.json`，本次未额外把关，请审批时重点确认。",
	"implement.self_review.repair.title":     "### 🤖 自检发现问题，正在自动修复（第 %d/%d 轮）",
	"implement.self_review.repair.hint":      "不需要你操作：修完会重新检查并再自检一轮，有结果我再发消息。",
	"implement.self_review.fixed_rounds":     "⚠️ 自检发现了问题，已自动修复 %d 轮并重新跑过检查。",
	"implement.self_review.remaining_rounds": "⚠️ 自检发现了问题，自动修复 %d 轮后仍有未解决的意见，请审批时确认：",
	"implement.self_review.recheck_missing":  "⚠️ 修复后没有再产出可解析的 `review.json`，修复结果未经复检，请人工确认。",
	"implement.self_review.security":         "⚠️ 自检给出的安全判断是「%s」，请人工确认。",

	"merge.prompt":        "确认无误回复 `@%s 合并`，或给这条评论加 👍，我会 squash merge 到主干并关闭本 issue。",
	"merge.ready":         "### 🤖 可以合并了",
	"merge.ci_fixed":      "### 🤖 CI 已自动修复",
	"merge.ci_fixed_body": "自动修复 %d 轮后检查全部通过。",

	"ci.wait.title": "### 🤖 正在等待 CI",
	"ci.wait.body":  "PR #%d 的检查还在跑：",
	"ci.wait.hint":  "不需要你操作：失败或卡住会自动修复（最多 `maxFixRounds` = %d 轮），有结果我再发消息。",

	"ci.repair.title": "### 🤖 CI 没过，自动修复（第 %d/%d 轮）",
	"ci.repair.hint":  "不需要你操作：修完会重新检查，通过后继续合并。",

	"ci.blocked.title": "### 🤖 暂不合并",
	"ci.blocked.body":  "CI 未通过或仍在等待：",
	"ci.blocked.hint":  "回复 **合并** 重试（会重新检查）。",

	"ci.fixed.body":       "自动修复 %d 轮后检查全部通过，继续合并。",
	"ci.approved":         "### 🤖 已自动批准 %d 个等待审批的 workflow run\n\n批准后重新检查 CI。",
	"ci.rounds_suffix":    "（已自动尝试修复 %d 轮）",
	"ci.no_change_suffix": "（自动修复未产生改动）",

	"merge.failed.title": "### 🤖 合并失败",
	"merge.failed.hint":  "回复 **合并** 重试。",

	"merge.pr.done_title": "### 🤖 已合并",
	"merge.done.title":    "### 🤖 已完成",
	"merge.done.pr":       "- PR #%d 已 squash merge 到 `%s`",
	"merge.done.branch":   "- 分支 `%s` 已删除，worktree 已清理",
	"merge.done.footer":   "本 issue 由自动化流程关闭。",

	"conflict.title":        "### 🤖 PR 有冲突，正在自动解决（第 %d/%d 轮）",
	"conflict.hint":         "把 `%s` 合进 `%s`、解决冲突并跑完检查，通过后直接合并，不需要你操作。",
	"conflict.blocked":      "PR 与 `%s` 有冲突，自动解决 %d 轮后仍未通过",
	"conflict.blocked_hint": "回复 **合并** 重试（仍会自动解决冲突）。",

	"bug.abort.title": "### 🤖 没有复现这个 bug",
	"bug.abort.hint":  "确认后可以回复 `@%s ok <补充信息>` 或 `@%s continue` 继续。",

	"error.title": "### 🤖 流程出错",
	"error.hint":  "给这条评论加 👍 或回复 `@%s continue` 继续。",

	"review.empty_summary":    "(没有给出总结)",
	"review.inline_title":     "### 行内意见",
	"review.failed.title":     "### 🤖 Review 失败",
	"review.failed.hint":      "回复 `@%s review` 重试。",
	"review.posted.title":     "### 🤖 Review 已提交",
	"review.posted.hint":      "同意上面的意见就给这条评论点 👍，我会按这些意见改代码、跑测试，检查通过后直接合并；不想合并就在合并前关掉这个 PR。",
	"review.nothing":          "### 🤖 这条 review 没有需要修改的地方",
	"review.footer":           "🤖 由 [issuekiller](%s) 生成 · 回复 `@%s review` 重新审查。",
	"review.interrupted_note": "> ⏱️ 审查代理在完成最终验证前被中止，上面的结论来自它已经写好的 `review.json`，最后几项检查可能没有跑完。",
	"review.dismissed":        "后续审查已不再要求修改，自动撤销这条 changes requested。",
	"review.dismissed_merge":  "审查意见已处理，合并前自动撤销这条 changes requested。",

	"security.banner_malicious":  "> 🛡️ **安全风险：%s** — 已停止自动执行、自动修复和自动合并，需人工确认。",
	"security.banner_suspicious": "> ⚠️ **可疑内容：%s** — 请留意下面的规则命中项，自动流程仍会继续。",
	"security.level.malicious":   "恶意",
	"security.level.suspicious":  "可疑",
	"security.level.none":        "无",
	"security.verdict":           "🛡️ security risk",
	"security.rules_title":       "### 命中的规则",
	"security.reasons_title":     "### 审查者的安全判断",
	"security.static_malicious":  "确定性扫描在 diff 中发现恶意模式，已跳过 agent 执行（不运行任何 PR 代码），需要人工确认后再处理。",
	"security.static_suspicious": "确定性扫描在 diff 中发现可疑模式，已跳过 agent 执行（不运行任何 PR 代码）；请人工确认这些位置。",
	"security.alert.title":       "### 🛡️ 安全风险提醒",
	"security.alert.body":        "这个 PR 被确定性扫描标记为恶意，自动修复和自动合并已停止。请人工检查下面的命中项，确认安全后再处理。",
	"security.alert.hint":        "确认安全后，删掉 `agent:security-risk` 标签并重新 review；在此之前不会自动合并。",
	"security.blocked":           "### 🤖 已标为安全风险\n\n这个 PR 已被安全扫描标记，自动修复和自动合并已停止。请人工检查风险项并处理；确认安全后删掉 `agent:security-risk` 标签并重新 review。",

	"modify.empty":              "告诉我要改什么：`@%s <具体指令>`。",
	"modify.cannot.title":       "### 🤖 无法直接修改这个 PR",
	"modify.cannot.body":        "它来自 fork `%s`，作者没有勾选 allow edits by maintainers，我没有推送权限。",
	"modify.cannot.hint":        "让作者勾选后再试；或者我也可以从 PR head 开一个新分支、另提一个 PR。",
	"modify.nochange":           "### 🤖 没有产生改动\n\nagent 认为按这条指令不需要改代码；如果它理解错了，补充说明后再试。",
	"modify.checks_failed":      "### 🤖 修改未推送：本地检查失败",
	"modify.checks_failed_hint": "再给一条指令，比如 `@%s 修掉失败的测试`。",
	"modify.done.title":         "### 🤖 已按指令更新 PR（%s）",
	"modify.done.default":       "改动已推送到 `%s`。",
	"modify.done.hint":          "继续修改直接 `@%s <指令>`。",
	"modify.done.merge_hint":    "检查通过后我会直接合并，不需要再操作；在此之前关掉 PR 可以取消合并。",

	"router.review_not_pr": "`review` 只用于 pull request；要让 agent 实现这个 issue，直接 @%s 描述需求即可。",

	"router.reply.ack":            "收到，有什么需要我做的就说一声。",
	"router.reply.notes_saved":    "收到，补充记下了，重试时会带上；回复 `@%s continue` 或给失败通知点 👍 即可重试。",
	"router.reply.retry_hint":     "收到；回复 `@%s continue` 或给失败通知点 👍 即可重试。",
	"router.reply.blocked_reason": "上次失败的原因是：\n\n```\n%s\n```\n\n回复 `@%s continue` 或给失败通知点 👍 可以重试。",
	"router.reply.working":        "收到，这轮还在处理中，有进展我会在这里更新。",
	"router.reply.merging":        "收到，正在合并，等它跑完。",
	"router.reply.done":           "这个 issue 已经完成了；如果还有后续需求，重新打开 issue 或提一个新 issue，我来处理。",
	"router.reply.cancelled":      "这个 issue 的任务已经取消了；要重新开始的话，把 issue 关掉再重新打开，我会重新规划。",
}

var scaffoldEN = map[string]string{
	"plan.title":     "### 🤖 Fix plan",
	"plan.footer":    "🤖 Generated by [issuekiller](%s) · Reply `@%s lgtm` / `@%s continue`, or add 👍 to this comment, to proceed.",
	"plan.truncated": "…(truncated)",

	"common.screenshots": "## Screenshots",
	"common.shot_before": "%s (before)",
	"common.shot_after":  "%s (after)",
	"common.ui_note":     "## UI verification",
	"common.no_ui":       "No UI change, no screenshots.",
	"common.ui_missing":  "⚠️ This change touches the UI but produced no before/after screenshots.",
	"common.ci_running":  "CI is running; failures or stuck jobs are repaired automatically and I will ask for the merge once it is green.",

	"checks.pass":         "✅ %d checks passed",
	"checks.fail":         "❌ %d/%d checks failed",
	"checks_failed.title": "### 🤖 Checks failed, stopping",
	"checks_failed.hint":  "Worktree kept at `%s`. Reply `@%s continue` to retry after fixing it.",

	"revise.title":           "### 🤖 Updated from feedback: %s",
	"revise.default_summary": "Changes pushed to the existing branch.",

	"implement.done.title": "### 🤖 Implemented: %s",

	"implement.pr.agent_note": "This is by an automated agent, not a human.",
	"implement.pr.summary":    "## What changed",
	"implement.pr.changes":    "### Changes",
	"implement.pr.commits":    "## Commits",
	"implement.pr.checks":     "## Checks",
	"implement.pr.tests":      "## Verification",

	"implement.self_review.title":            "## Self-review",
	"implement.self_review.clean":            "✅ The pre-PR self-review found nothing to fix.",
	"implement.self_review.missing":          "⚠️ The self-review produced no readable `review.json`, so this PR got no extra check; please look closer when approving.",
	"implement.self_review.repair.title":     "### 🤖 Self-review found problems, repairing (round %d/%d)",
	"implement.self_review.repair.hint":      "Nothing needed from you: the repair reruns the checks and a fresh self-review; I will report the result.",
	"implement.self_review.fixed_rounds":     "⚠️ The self-review found problems; the branch was repaired automatically and the checks pass again (rounds used: %d).",
	"implement.self_review.remaining_rounds": "⚠️ The self-review found problems, and some were still open after the automatic repairs (rounds used: %d); please confirm them when approving:",
	"implement.self_review.recheck_missing":  "⚠️ The re-check after the repair produced no readable `review.json`, so those fixes were not reviewed; please confirm them yourself.",
	"implement.self_review.security":         "⚠️ The self-review rated the security risk as “%s”; please confirm.",

	"merge.prompt":        "Reply `@%s merge`, or add 👍 to this comment, and I will squash-merge it into the base branch and close the issue.",
	"merge.ready":         "### 🤖 Ready to merge",
	"merge.ci_fixed":      "### 🤖 CI repaired automatically",
	"merge.ci_fixed_body": "All checks pass after %d automatic repair round(s).",

	"ci.wait.title": "### 🤖 Waiting for CI",
	"ci.wait.body":  "Checks for PR #%d are still running:",
	"ci.wait.hint":  "Nothing needed from you: failures or stuck jobs are repaired automatically (up to `maxFixRounds` = %d rounds); I will report the result.",

	"ci.repair.title": "### 🤖 CI failed, repairing (round %d/%d)",
	"ci.repair.hint":  "Nothing needed from you: I will re-check after the repair and continue merging once it is green.",

	"ci.blocked.title": "### 🤖 Not merging yet",
	"ci.blocked.body":  "CI failed or is still waiting:",
	"ci.blocked.hint":  "Reply **merge** to retry (the checks run again).",

	"ci.fixed.body":       "All checks pass after %d repair round(s); continuing to merge.",
	"ci.approved":         "### 🤖 Approved %d workflow run(s) waiting for approval\n\nRe-checking CI now.",
	"ci.rounds_suffix":    " (%d automatic repair round(s) attempted)",
	"ci.no_change_suffix": " (the automatic repair made no change)",

	"merge.failed.title": "### 🤖 Merge failed",
	"merge.failed.hint":  "Reply **merge** to retry.",

	"merge.pr.done_title": "### 🤖 Merged",
	"merge.done.title":    "### 🤖 Done",
	"merge.done.pr":       "- PR #%d was squash-merged into `%s`",
	"merge.done.branch":   "- branch `%s` deleted, worktree removed",
	"merge.done.footer":   "This issue was closed by the automation.",

	"conflict.title":        "### 🤖 PR has conflicts, resolving automatically (round %d/%d)",
	"conflict.hint":         "Merging `%s` into `%s`, resolving the conflicts and running the checks; it merges automatically once green.",
	"conflict.blocked":      "PR still conflicts with `%s` after %d automatic resolution round(s)",
	"conflict.blocked_hint": "Reply **merge** to retry (conflicts are resolved automatically).",

	"bug.abort.title": "### 🤖 Could not reproduce the bug",
	"bug.abort.hint":  "Reply `@%s ok <details>` or `@%s continue` to proceed.",

	"error.title": "### 🤖 Something went wrong",
	"error.hint":  "Add 👍 to this comment or reply `@%s continue` to continue.",

	"review.empty_summary":    "(no summary provided)",
	"review.inline_title":     "### Inline findings",
	"review.failed.title":     "### 🤖 Review failed",
	"review.failed.hint":      "Reply `@%s review` to retry.",
	"review.posted.title":     "### 🤖 Review posted",
	"review.posted.hint":      "Add 👍 to this comment to accept the findings; I will fix the PR, run the tests and merge it once the checks pass. Close the PR before it merges to stop that.",
	"review.nothing":          "### 🤖 This review has nothing to fix",
	"review.footer":           "🤖 Generated by [issuekiller](%s) · `@%s review` runs it again.",
	"review.interrupted_note": "> ⏱️ The review agent was stopped before it finished verifying; the findings above come from the `review.json` it had already written, so the last checks may not have completed.",
	"review.dismissed":        "A later review no longer requests changes; clearing this block automatically.",
	"review.dismissed_merge":  "The findings were addressed; clearing this changes-requested block before the merge.",

	"security.banner_malicious":  "> 🛡️ **Security risk: %s** — automatic execution, fixes and merges are stopped until a maintainer confirms.",
	"security.banner_suspicious": "> ⚠️ **Suspicious change: %s** — review the matched rules below; the normal flow continues.",
	"security.level.malicious":   "malicious",
	"security.level.suspicious":  "suspicious",
	"security.level.none":        "none",
	"security.verdict":           "🛡️ security risk",
	"security.rules_title":       "### Matched rules",
	"security.reasons_title":     "### Reviewer's security assessment",
	"security.static_malicious":  "The deterministic scan found malicious patterns in the diff, so the agent was skipped (no PR code ran) and a maintainer must confirm before this is handled.",
	"security.static_suspicious": "The deterministic scan found suspicious patterns in the diff, so the agent was skipped (no PR code ran); a maintainer should confirm these lines.",
	"security.alert.title":       "### 🛡️ Security risk",
	"security.alert.body":        "The deterministic scan flagged this PR as malicious, so automatic fixes and merges are stopped. Review the matches below before doing anything else.",
	"security.alert.hint":        "Once you are sure it is safe, remove the `agent:security-risk` label and run the review again; until then it never merges automatically.",
	"security.blocked":           "### 🤖 Marked as a security risk\n\nThis PR is flagged by the security scan, so automatic fixes and merges are stopped. Review the findings first; when it is safe, remove the `agent:security-risk` label and run the review again.",

	"modify.empty":              "Tell me what to change: `@%s <instruction>`.",
	"modify.cannot.title":       "### 🤖 Cannot modify this PR directly",
	"modify.cannot.body":        "It comes from fork `%s` and the author did not allow edits by maintainers, so I cannot push.",
	"modify.cannot.hint":        "Ask the author to enable it, or I can open a new branch and PR from the head instead.",
	"modify.nochange":           "### 🤖 No changes\n\nThe agent decided the instruction needs no code change; clarify and retry if that is wrong.",
	"modify.checks_failed":      "### 🤖 Not pushed: local checks failed",
	"modify.checks_failed_hint": "Send another instruction, e.g. `@%s fix the failing tests`.",
	"modify.done.title":         "### 🤖 PR updated as instructed (%s)",
	"modify.done.default":       "Changes pushed to `%s`.",
	"modify.done.hint":          "For further edits just `@%s <instruction>`.",
	"modify.done.merge_hint":    "I will merge it once the checks pass; no further action needed. Close the PR before then to stop the merge.",

	"router.review_not_pr": "`review` only applies to pull requests; mention @%s with your request to implement this issue instead.",

	"router.reply.ack":            "Got it — let me know if there's anything you'd like me to do.",
	"router.reply.notes_saved":    "Noted — I'll carry this into the retry; reply `@%s continue` or add 👍 to the failure notice to retry.",
	"router.reply.retry_hint":     "Got it — reply `@%s continue` or add 👍 to the failure notice to retry.",
	"router.reply.blocked_reason": "The last failure was:\n\n```\n%s\n```\n\nReply `@%s continue` or add 👍 to the failure notice to retry.",
	"router.reply.working":        "Got it — this round is still running; I'll post an update here when there's progress.",
	"router.reply.merging":        "Got it — the merge is running; I'll report back when it finishes.",
	"router.reply.done":           "This issue is already done; if there's follow-up work, reopen the issue or open a new one and I'll pick it up.",
	"router.reply.cancelled":      "This issue's task was cancelled; to start over, close the issue and reopen it and I'll make a fresh plan.",
}

// language is the concrete scaffolding language for a task: an explicit
// config.language wins, otherwise the issue/PR text decides.
func (app *AppContext) language(number int) string {
	configured := strings.TrimSpace(app.Repo.Language)
	if configured == "" && app.Cfg != nil {
		configured = strings.TrimSpace(app.Cfg.Language)
	}
	if configured != "" && !strings.EqualFold(configured, "auto") {
		if strings.HasPrefix(strings.ToLower(configured), "zh") {
			return "zh"
		}
		return "en"
	}
	sample := ""
	if app.Store != nil {
		st := app.Store.Issue(app.Repo.FullName, number)
		if st.Issue != nil {
			sample = st.Issue.Title + "\n" + st.Issue.Body
		}
		if sample == "" {
			sample = st.Plan
		}
	}
	return detectLanguage(sample)
}

// text returns a scaffolding string in the task's language, formatted with args.
func (app *AppContext) text(number int, key string, args ...any) string {
	return scaffoldText(app.language(number), key, args...)
}

func scaffoldText(lang, key string, args ...any) string {
	set := scaffoldEN
	if lang == "zh" {
		set = scaffoldZH
	}
	format, ok := set[key]
	if !ok {
		format = scaffoldEN[key]
	}
	if format == "" {
		return key
	}
	if len(args) == 0 {
		return format
	}
	return fmt.Sprintf(format, args...)
}

// detectLanguage picks the scaffolding language for a text sample. Only zh and
// en have catalogs; everything else (kana, hangul, Latin) falls back to English.
func detectLanguage(sample string) string {
	var han, latin, kana, hangul int
	for _, r := range sample {
		switch {
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.Is(unicode.Latin, r):
			latin++
		}
	}
	if kana > 0 || hangul > 0 {
		return "en"
	}
	if han >= 4 && han*3 >= latin {
		return "zh"
	}
	return "en"
}
