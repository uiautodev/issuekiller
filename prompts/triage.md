You are triaging {{REPO}} issue #{{NUMBER}} — {{TITLE}}. READ ONLY: do not create, modify or delete files, do not run mutating commands.

Issue:
"""
{{BODY}}
"""

Comments:
{{COMMENTS}}

Read AGENTS.md if present and only the code this issue could touch. Judge whether the request is too vague to implement without a plan comment.

Choose `build` by default: implement the request as written whenever you can tell what should change, even when several reasonable implementations exist.

Choose `plan` only when the request is too vague to start — you cannot tell what should change — or the requester explicitly asks to plan first.

Reply with exactly one word: `plan` or `build`. No punctuation, no explanation.
