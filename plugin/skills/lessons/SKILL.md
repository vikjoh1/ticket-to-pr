---
name: lessons
description: Reviewed lessons from earlier ticket-to-pr runs, per repo (quirks, commands that work, known failures on main). The orchestrator uses it at the start of every run, before the spec, with the repo name as argument.
---

# Lessons

1. Read `repos/<repo name without owner>.md` next to this file, with the Read tool. No such file means no lessons yet: carry on.
2. Use the lessons in your spec and plan. A lesson can be out of date: where it disagrees with the code, the code wins.
3. Subagents do not load this skill. Copy the bullets that matter for this ticket into each subagent's prompt, under "Known about this repo".

These files are read-only for you: a human adds to them. Write new lessons, including "lesson X is out of date", to the lessons file your instructions name.
