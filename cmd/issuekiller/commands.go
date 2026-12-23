package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

func isMention(text, login string) bool {
	if text == "" || login == "" {
		return false
	}
	pattern := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(login) + `([^A-Za-z0-9-]|$)`)
	return pattern.MatchString(text)
}

// stripQuotedLines drops the lines a GitHub quote-reply wraps in "> " (and the
// blank lines around them), so the daemon parses what the author actually
// wrote instead of the quoted text. A quote-reply that ends in
// "@agent continue" therefore parses as a command, and a mention that only
// exists inside the quote does not count as addressing the agent. A line
// that merely looks like a quote (">5", a shell redirect) is dropped from
// parsing too; the full body is still what the coding agent sees in the
// issue comments, so nothing is lost there.
func stripQuotedLines(body string) string {
	lines := strings.Split(body, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Trim(strings.Join(kept, "\n"), " \t\r\n")
}

// resolveCommand returns the command a comment carries. Only approvers can
// command the agent, the comment must mention it, and the author's own words
// (quoted lines stripped) must be the command itself. Prose like
// "把按钮合并到 input-group 里" therefore never merges a PR by accident.
func resolveCommand(body string, isApprover bool, agentLogin string) string {
	body = stripQuotedLines(body)
	if !isApprover || !isMention(body, agentLogin) {
		return ""
	}
	text := strings.ToLower(stripMention(body, agentLogin))
	text = strings.TrimFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, filler := range []string{"吧", "了", "谢谢", "thanks", "please", "thx"} {
		text = strings.TrimSpace(strings.TrimSuffix(text, filler))
	}
	switch text {
	case "lgtm", "continue", "继续":
		return "approve"
	case "合并", "merge", "ship":
		return "merge"
	case "cancel", "stop", "停止":
		return "cancel"
	case "review", "review pr", "cr", "审查":
		return "review"
	case "apply", "apply review", "应用":
		return "apply"
	}
	return ""
}

// approvalWords are the English words that approve a plan when they open a
// comment. The rest of the comment becomes extra instructions for the coding
// stage.
var approvalWords = []string{"okay", "continue", "approve", "lgtm", "yes", "ok", "go"}

// approvalWithNotes recognizes "<approval word> <extra instructions>" after
// the mention. The word must be the first token and must not run into another
// Latin word ("good" is not "go").
func approvalWithNotes(body, agentLogin string) (bool, string) {
	body = stripQuotedLines(body)
	if !isMention(body, agentLogin) {
		return false, ""
	}
	text := strings.TrimSpace(stripMention(body, agentLogin))
	text = strings.TrimLeft(text, " \t\r\n!！。.,，~～…、:：;；-—")
	lower := strings.ToLower(text)
	for _, word := range approvalWords {
		if !strings.HasPrefix(lower, word) {
			continue
		}
		rest := text[len(word):]
		if rest != "" {
			next := []rune(rest)[0]
			if next < 128 && (next == '_' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9')) {
				continue
			}
		}
		notes := strings.TrimLeft(rest, " \t\r\n!！。.,，~～…、:：;；-—")
		return true, strings.TrimRight(notes, " \t\r\n")
	}
	return false, ""
}

func stripMention(text, login string) string {
	if login == "" {
		return text
	}
	pattern := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(login))
	return pattern.ReplaceAllString(text, " ")
}

// looksLikeQuestion distinguishes explicit questions from instructions. A
// trailing question mark counts unless the text is a polite imperative such as
// "Can you add a test?"; an embedded why/what/how still makes it a question, so
// "Could you tell me why it failed?" asks for the failure reason.
// Question particles and openers remain supported. URL query strings are not
// terminal punctuation and therefore do not count.
func looksLikeQuestion(text string) bool {
	trimmed := strings.TrimSpace(text)
	if strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "？") {
		lower := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(trimmed, "?"), "？")))
		if containsWord(lower, "why", "what", "how", "when", "where", "which", "who") {
			return true
		}
		for _, prefix := range []string{"can you ", "could you ", "would you ", "will you ", "please "} {
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			rest := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "please "))
			for _, verb := range []string{"add", "fix", "also", "test", "check", "update", "change", "remove", "make", "run", "use", "keep", "handle", "refactor", "rename", "move", "improve", "adjust", "ensure", "retry", "continue", "merge", "apply", "review"} {
				if rest == verb || strings.HasPrefix(rest, verb+" ") {
					return false
				}
			}
			return true
		}
		return true
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"为什么", "怎么", "怎样", "如何", "什么", "为啥"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range []string{"吗", "呢", "么"} {
		if strings.HasSuffix(trimmed, suffix) {
			return true
		}
	}
	return false
}

// containsWord reports whether one of words appears as a standalone word, so
// "why" matches "why did it fail" but not "somewhy".
func containsWord(text string, words ...string) bool {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, field := range fields {
		for _, word := range words {
			if field == word {
				return true
			}
		}
	}
	return false
}

// isAgentComment reports whether a comment is daemon output rather than a
// command. Comments written before the marker existed all start with the
// bot heading.
func isAgentComment(body string) bool {
	return hasAgentMarker(body) ||
		strings.HasPrefix(strings.TrimSpace(body), "### 🤖")
}

const bugLabel = "bug"

// enhancementLabel forces the auto mode to plan first. A bug still wins over
// it: a bug is reproduced before anything is planned.
const enhancementLabel = "enhancement"

func hasLabel(issue Issue, name string) bool {
	for _, label := range issue.Labels {
		if strings.EqualFold(label.Name, name) {
			return true
		}
	}
	return false
}

func isRelevantIssue(issue Issue, agentLogin string) bool {
	if issue.PullRequest != nil {
		return false
	}
	if strings.EqualFold(issue.User.Login, agentLogin) {
		return false
	}
	for _, assignee := range issue.Assignees {
		if strings.EqualFold(assignee.Login, agentLogin) {
			return true
		}
	}
	return isMention(issue.Title+"\n"+issue.Body, agentLogin)
}

func (r *Router) HandleTrigger(ctx context.Context, fullName string, trigger Trigger) {
	app := r.contexts[fullName]
	if app == nil {
		r.log.Warn("no context for repo %s", fullName)
		return
	}
	r.log.Debug("trigger %s type=%s issue=%d sender=%s delivery=%s", fullName, trigger.Type, trigger.IssueNumber, trigger.Sender, trigger.DeliveryID)

	if trigger.DeliveryID != "" {
		if r.store.IsDeliveryProcessed(fullName, trigger.DeliveryID) {
			r.log.Debug("skip processed delivery %s", trigger.DeliveryID)
			return
		}
		r.store.MarkDeliveryProcessed(fullName, trigger.DeliveryID)
	}
	selfComment := strings.EqualFold(trigger.Sender, r.agentLogin)
	if selfComment {
		if trigger.Type != "comment" || isAgentComment(trigger.CommentBody) {
			r.log.Debug("ignore trigger from agent itself")
			return
		}
		// The bot account is also the owner's GitHub identity in practice; a
		// comment that the daemon did not write is a human command.
		r.log.Info("comment %d from the bot account has no agent marker; treating it as a user command", trigger.CommentID)
	}

	if trigger.Type == "comment" {
		wasProcessed := r.store.IsCommentProcessed(fullName, trigger.IssueNumber, trigger.CommentID)
		if r.shouldSkipComment(fullName, trigger) {
			r.log.Debug("skip processed comment %d", trigger.CommentID)
			return
		}
		r.store.MarkCommentProcessed(fullName, trigger.IssueNumber, trigger.CommentID)

		st := r.store.Issue(fullName, trigger.IssueNumber)
		// Only the author's own words count: quoted lines (usually the
		// bot's own failure notice, which itself contains an "@agent
		// continue" hint) must not address the agent or carry a command.
		unquoted := stripQuotedLines(trigger.CommentBody)
		words := strings.TrimSpace(stripMention(unquoted, r.agentLogin))
		mentioned := isMention(unquoted, r.agentLogin) || (words != "" && isMention(trigger.CommentBody, r.agentLogin))
		isApprover := selfComment
		for _, login := range app.Repo.Approvers {
			if strings.EqualFold(login, trigger.Sender) {
				isApprover = true
				break
			}
		}
		command := resolveCommand(unquoted, isApprover, r.agentLogin)
		// 👀 means "seen": every approver comment on a tracked issue gets
		// one, and so does any @-mention from anyone else. What the bot
		// writes or does beyond that still needs an approver mention.
		if !selfComment && ((st.Phase != "" && isApprover) || mentioned) {
			react(ctx, app, trigger, "eyes")
		}
		r.log.Info("comment trigger %s#%d from @%s mentioned=%v command=%s", fullName, trigger.IssueNumber, trigger.Sender, mentioned, firstNonEmpty(command, "-"))

		key := fmt.Sprintf("%s#%d", fullName, trigger.IssueNumber)

		if command == "cancel" && (st.Phase == "new" || st.Phase == "planning" || st.Phase == "awaiting_approval" || st.Phase == "blocked" || st.Phase == "implementing" || st.Phase == "pr_open") {
			r.requestCancel(ctx, app, fullName, trigger.IssueNumber, trigger)
			return
		}

		if command == "merge" && (st.Phase == "pr_open" || (st.Phase == "blocked" && st.PRNumber > 0)) {
			r.enqueueIssueMerge(app, fullName, trigger.IssueNumber, trigger)
			return
		}

		// A merge command on a pull request the daemon does not own lands it
		// directly: resolve conflicts, run the checks and squash-merge.
		if command == "merge" {
			mergeKey := fmt.Sprintf("%s#%d#mergepr", fullName, trigger.IssueNumber)
			r.enqueue(fullName, mergeKey, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil || issue.State != "open" {
					return
				}
				if issue.PullRequest == nil {
					app.Log.Info("merge command on %s#%d which is not a pull request", fullName, trigger.IssueNumber)
					return
				}
				pr, err := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("merge PR %s#%d: %v", fullName, trigger.IssueNumber, err)
					return
				}
				doMergePR(jobCtx, app, trigger, pr)
			})
			return
		}

		if command == "approve" && (st.Phase == "awaiting_approval" || st.Phase == "blocked") {
			app.GH.SetAgentState(ctx, fullName, trigger.IssueNumber, workingLabel)
			app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
				state.Phase = "implementing"
			})
			r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				doImplement(jobCtx, app, trigger, issue, st)
			})
			return
		}

		if command == "apply" && isApprover {
			r.enqueueReviewFix(ctx, app, fullName, trigger.IssueNumber, trigger.Sender)
			return
		}

		if command == "review" && isApprover {
			reviewKey := fmt.Sprintf("%s#%d#review", fullName, trigger.IssueNumber)
			r.store.SetReviewPhase(fullName, trigger.IssueNumber, "reviewing")
			r.enqueue(fullName, reviewKey, stagePlan, func(jobCtx context.Context) {
				// Nothing before doReviewPR is a review result: clear the row
				// when the target turns out not to be reviewable.
				clearReview := func(phase string) {
					r.store.SetReviewPhase(fullName, trigger.IssueNumber, phase)
				}
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("review %s#%d: %v", fullName, trigger.IssueNumber, err)
					clearReview("reviewfailed")
					return
				}
				if issue.State != "open" {
					clearReview("")
					return
				}
				if issue.PullRequest == nil {
					_, _ = app.GH.PostComment(jobCtx, fullName, trigger.IssueNumber,
						fmt.Sprintf(app.text(trigger.IssueNumber, "router.review_not_pr"), r.agentLogin))
					clearReview("")
					return
				}
				pr, err := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					app.Log.Warn("review %s#%d: get PR: %v", fullName, trigger.IssueNumber, err)
					clearReview("reviewfailed")
					return
				}
				doReviewPR(jobCtx, app, trigger, pr)
			})
			return
		}

		if mentioned && isApprover && (st.Phase == "" || st.Phase == "new") {
			r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				if issue.PullRequest != nil {
					if !mentioned || !isApprover {
						app.Log.Info("ignoring comment on pull request %s#%d (no approver instruction)", fullName, trigger.IssueNumber)
						return
					}
					pr, prErr := app.GH.GetPR(jobCtx, fullName, trigger.IssueNumber)
					if prErr != nil {
						app.Log.Warn("modify PR %s#%d: %v", fullName, trigger.IssueNumber, prErr)
						return
					}
					// An instruction-only modify leaves the merge to the
					// maintainer: only the review thumbs-up pre-approves it.
					doModifyPR(jobCtx, app, trigger, pr, strings.TrimSpace(stripMention(trigger.CommentBody, r.agentLogin)), false)
					return
				}
				if isRelevantIssue(issue, r.agentLogin) || mentioned {
					r.startIssueFirstStage(jobCtx, app, trigger, issue)
				}
			})
			return
		}

		// "<approval word> <instructions>" on a pending plan starts the work and
		// forwards the rest of the comment to the coding stage.
		if command == "" && mentioned && isApprover && (st.Phase == "awaiting_approval" || st.Phase == "blocked") {
			if approved, notes := approvalWithNotes(unquoted, r.agentLogin); approved {
				app.GH.SetAgentState(ctx, fullName, trigger.IssueNumber, workingLabel)
				app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
					state.Phase = "implementing"
				})
				r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
					issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
					if err != nil {
						blockIssue(jobCtx, app, trigger.IssueNumber, err)
						return
					}
					if issue.State != "open" {
						return
					}
					// The approval above already moved the phase to implementing
					// before queueing, so checking for the old phase here would
					// always bail and leave the issue stuck without a job. Only
					// skip when something else (cancel, restart) superseded it.
					current := r.store.Issue(fullName, trigger.IssueNumber)
					if current.Phase != "implementing" {
						return
					}
					if notes != "" && !wasProcessed {
						app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
							state.ExtraNotes = appendExtraNotes(state.ExtraNotes, notes)
						})
						app.Log.Info("owner approved %s#%d with instructions: %s", fullName, trigger.IssueNumber, notes)
					}
					current = r.store.Issue(fullName, trigger.IssueNumber)
					doImplement(jobCtx, app, trigger, issue, current)
				})
				return
			}
		}

		// Feedback on a pending plan rewrites the plan instead of being dropped.
		if mentioned && words != "" && isApprover && st.Phase == "awaiting_approval" {
			r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				current := r.store.Issue(fullName, trigger.IssueNumber)
				if current.Phase != "awaiting_approval" {
					return
				}
				r.log.Info("plan feedback on %s#%d; regenerating the plan", fullName, trigger.IssueNumber)
				doPlan(jobCtx, app, trigger, issue)
			})
			return
		}

		// A mention with prose (not a command) on an issue with an open PR is
		// feedback: keep working on the same branch instead of merging.
		if mentioned && words != "" && isApprover && st.Phase == "pr_open" {
			r.enqueue(fullName, key, stageWork, func(jobCtx context.Context) {
				issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
				if err != nil {
					blockIssue(jobCtx, app, trigger.IssueNumber, err)
					return
				}
				if issue.State != "open" {
					return
				}
				doRevise(jobCtx, app, trigger, issue, st)
			})
			return
		}

		r.handleUnroutedComment(ctx, app, fullName, trigger, st, unquoted, words, mentioned, isApprover, wasProcessed)
		return
	}

	if trigger.Type == "issue" {
		st := r.store.Issue(fullName, trigger.IssueNumber)
		if st.Phase != "" && st.Phase != "new" && st.Phase != "planning" {
			r.log.Debug("issue trigger for %s#%d ignored (phase=%s)", fullName, trigger.IssueNumber, st.Phase)
			return
		}
		key := fmt.Sprintf("%s#%d", fullName, trigger.IssueNumber)
		r.enqueue(fullName, key, stagePlan, func(jobCtx context.Context) {
			issue, err := app.GH.GetIssue(jobCtx, fullName, trigger.IssueNumber)
			if err != nil {
				blockIssue(jobCtx, app, trigger.IssueNumber, err)
				return
			}
			if issue.State != "open" {
				return
			}
			if !isRelevantIssue(issue, r.agentLogin) && st.Phase != "planning" {
				return
			}
			comments, err := app.GH.ListComments(jobCtx, fullName, trigger.IssueNumber)
			if err == nil {
				ids := make([]int64, 0, len(comments))
				last := int64(0)
				for _, comment := range comments {
					ids = append(ids, comment.ID)
					last = comment.ID
				}
				app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
					state.Phase = "new"
					state.ProcessedComments = ids
					state.LastCommentID = last
				})
			}
			r.startIssueFirstStage(jobCtx, app, trigger, issue)
		})
	}
}

func isChatter(text string) bool {
	words := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(text)), func(r rune) bool {
		switch r {
		case ' ', '\t', '\r', '\n', '.', '!', '！', '?', '？', ',', '，', '。', '~', '～', '…':
			return true
		default:
			return false
		}
	})
	if len(words) == 0 {
		return false
	}
	phrases := []string{"thank you so much", "looks good to me", "thanks a lot", "thank you", "looks good", "got it", "thanks", "thx", "lgtm", "good", "好的", "谢谢", "收到", "明白", "ok", "okay"}
	for len(words) > 0 {
		matched := false
		for _, phrase := range phrases {
			phraseWords := strings.Fields(phrase)
			if len(phraseWords) > len(words) {
				continue
			}
			equal := true
			for i, word := range phraseWords {
				if words[i] != word {
					equal = false
					break
				}
			}
			if equal {
				words = words[len(phraseWords):]
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// replyToComment posts a short collaborator reply on the issue. The body
// comes from the scaffold catalogs, never from the comment text, so a
// stranger's words can never steer what the bot writes.
func (r *Router) replyToComment(ctx context.Context, app *AppContext, trigger Trigger, key string, args ...any) {
	body := app.text(trigger.IssueNumber, key, args...)
	if _, err := app.GH.PostComment(ctx, app.Repo.FullName, trigger.IssueNumber, body); err != nil {
		r.log.Warn("reply to comment %d on %s#%d: %v", trigger.CommentID, app.Repo.FullName, trigger.IssueNumber, err)
		return
	}
	r.log.Info("replied to comment %d on %s#%d (%s)", trigger.CommentID, app.Repo.FullName, trigger.IssueNumber, key)
}

// ExtraNotes is rendered verbatim into the implement prompt, so one long
// comment must not inflate it. The caller skips a comment it already filed;
// this only bounds a single note and the combined text. The cap mirrors the
// plan's 55 KB prompt limit.
const (
	maxExtraNoteLines  = 40
	maxExtraNotesBytes = 55000
)

// appendExtraNotes merges a comment-derived note into ExtraNotes, keeping the
// newest lines of the note and the newest part of the combined text.
func appendExtraNotes(existing, note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return existing
	}
	note = strings.TrimSpace(tailString(note, maxExtraNoteLines))
	merged := note
	if existing = strings.TrimSpace(existing); existing != "" {
		merged = existing + "\n" + note
	}
	if len(merged) > maxExtraNotesBytes {
		merged = strings.ToValidUTF8(merged[len(merged)-maxExtraNotesBytes:], "")
	}
	return merged
}

// handleUnroutedComment answers an approver comment that matched no command
// and no task route, so the daemon never silently ignores the owner. It only
// ever replies or files notes: it never starts work, and a non-approver
// never reaches it (their @-mentions get the 👀 above and nothing else).
// A comment that is only a quote has nothing new to answer and stays silent.
func (r *Router) handleUnroutedComment(ctx context.Context, app *AppContext, fullName string, trigger Trigger, st IssueState, unquoted, words string, mentioned, isApprover, wasProcessed bool) {
	if !isApprover || !mentioned {
		r.log.Info("comment on %s#%d ignored (phase=%s)", fullName, trigger.IssueNumber, firstNonEmpty(st.Phase, "none"))
		return
	}
	if strings.TrimSpace(unquoted) == "" {
		r.log.Info("comment on %s#%d ignored (quote only)", fullName, trigger.IssueNumber)
		return
	}
	if words == "" {
		r.replyToComment(ctx, app, trigger, "router.reply.ack")
		return
	}
	if isChatter(words) {
		if st.Phase == "blocked" {
			r.replyToComment(ctx, app, trigger, "router.reply.retry_hint", r.agentLogin)
			return
		}
		r.log.Info("comment on %s#%d ignored (chatter)", fullName, trigger.IssueNumber)
		return
	}
	switch st.Phase {
	case "blocked":
		if looksLikeQuestion(words) {
			if strings.TrimSpace(st.BlockedReason) != "" {
				// BlockedReason can be raw agent output or a multi-KB error;
				// only the last lines are useful, and an inner fence must not
				// break out of the ``` block the reply wraps it in.
				reason := strings.ReplaceAll(tailString(st.BlockedReason, 10), "```", "` ` `")
				r.replyToComment(ctx, app, trigger, "router.reply.blocked_reason", reason, r.agentLogin)
			} else {
				r.replyToComment(ctx, app, trigger, "router.reply.ack")
			}
			return
		}
		// An edit is re-delivered with Trigger.Reprocess; the original note is
		// already in ExtraNotes, so keep it instead of duplicating the text.
		if wasProcessed {
			r.log.Info("edited comment %d on %s#%d already filed; keeping previous notes", trigger.CommentID, fullName, trigger.IssueNumber)
			return
		}
		// Extra instructions for the retry: the implement prompt renders
		// ExtraNotes, so they are carried into the next run.
		note := strings.TrimSpace(words)
		app.Store.UpdateIssue(fullName, trigger.IssueNumber, func(state *IssueState) {
			state.ExtraNotes = appendExtraNotes(state.ExtraNotes, note)
		})
		r.replyToComment(ctx, app, trigger, "router.reply.notes_saved", r.agentLogin)
	case "planning", "implementing":
		r.replyToComment(ctx, app, trigger, "router.reply.working")
	case "merging":
		r.replyToComment(ctx, app, trigger, "router.reply.merging")
	case "done":
		r.replyToComment(ctx, app, trigger, "router.reply.done")
	case "cancelled":
		r.replyToComment(ctx, app, trigger, "router.reply.cancelled")
	default:
		r.replyToComment(ctx, app, trigger, "router.reply.ack")
	}
}
