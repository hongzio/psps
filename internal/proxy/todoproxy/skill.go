package todoproxy

// The address and the limits cannot say when a todo is the right tool, or
// what it should hold; the skill does.

const skill = `---
name: psps-todo
description: How to put a prompt aside for later on your psps todo list, the
  list your operator keeps for you, and to see or remove what is on it. Use
  when something comes up that is not for now (a follow-up, a loose end,
  something to look at once this is done) and should not be lost, when asked
  to note something for later, or to see what waits on your list. Claude
  Code's own todo list lives in this process and this conversation; this one
  is kept by psps and your operator sees it.
---

# Your todo list

psps keeps a todo list for you: prompts put aside to be sent to you later.
Your operator puts things on it, and you can too, through PSPS_TODO_URL, your
own address at psps. It carries a token that names you: use it as it is, and
do not pass it on.

Your operator sees the whole list. A todo is sent to you later in one of two
ways, both the operator's: they take it into a message they write you, or they
mark it to be sent by itself, oldest first, one each time you go idle after a
turn. You cannot mark one yourself, so a todo you put aside waits until your
operator picks it up. It is not a reminder to yourself, and not a schedule:
for something to come back to at a time, use a cron (the psps-cron skill), if
this isolation has it.

Whoever reads a todo later is you without this conversation's context, or your
operator. Write it the way you would brief a colleague: what to do, where, and
why it was put aside.

Your todos (JSON, oldest first: each one's id, text, auto, true for one your
operator has sent by itself, self, true for those you put aside, and
created_at):

    curl -sS "$PSPS_TODO_URL"

Put one aside:

    curl -sS "$PSPS_TODO_URL" --data-binary @- <<'JSON'
    {"text": "In ~/work/app, TestUpload is flaky on CI (it passed on rerun in run 4812). Find out why: it looks like a race on the temp dir."}
    JSON

Remove one you put aside, when it is done or no longer needed:

    curl -sS -X DELETE "$PSPS_TODO_URL/3"

- Put a todo aside for what you will not do now and should not be lost. What
  you are about to do anyway needs none.
- Remove a todo of yours once it is done, or no longer worth doing.
- The todos your operator put aside are theirs: you see them, and only they
  remove them. When you have done one, say so in your answer.

## When it is refused

The refusal says why, in a sentence: an empty todo or one over 64 KiB, fifty
todos of your own already, "auto" (only your operator has a todo sent by
itself), a todo of your operator's, or an isolation whose operator has not
turned todos on (` + "`psps iso expose <isolation> todo`" + `). Report the last
rather than looking for another way.
`
