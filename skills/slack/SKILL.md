---
name: slack
description: Use before any Slack MCP write (draft, redraft, v2, send, schedule, file share) and on every attached_draft_exists error. The MCP cannot list, edit or delete drafts; this covers drafting once, revising to v2 without getting stuck, and sending so no stale draft stays behind.
---

# Slack

## Writes need Q's go

Sending, scheduling and sharing a file publish to other people and cannot be undone through the
MCP. Draft unless Q has said send.

## Drafts

Slack allows one unsent draft per channel and one per thread. The MCP can create a draft and send a
message. It has no tool to list, edit or delete a draft, so a second `slack_send_message_draft` to
the same place fails with `attached_draft_exists` and saves nothing. Retrying never helps.

1. Iterate the text in chat first. Create the Slack draft once, when Q approves the text or asks
   to see it in Slack.
2. Write down the `draft_id`, `channel_id` and `thread_ts` of every draft you create, in your
   reply to Q. A later session finds them in the transcript.
3. When Q says send a text-only draft, call `slack_send_message` with the same `channel_id`,
   `thread_ts`, the final text and `draft_id`. Slack sends the message and deletes the draft.
   `draft_id` deletes a draft only this way, by sending it. `slack_send_message` takes no
   `file_ids`, so for a draft with files, ask Q to send it from Slack.

### Revising a draft that exists (v2)

Never call `slack_send_message_draft` again for that channel or thread.

1. Show v2 in chat.
2. Line 1 of the reply: `In Slack, open Drafts & sent, delete the draft in <channel or thread>,
   then say go.` Name the thread when the draft is a thread reply. Clearing the channel composer
   leaves a thread draft in place.
3. On go, call `slack_send_message_draft` once with v2 and record the new `draft_id`.

Upload fresh copies of any attached files for v2. Deleting a draft deletes its unshared files, so
never reuse file IDs.

### attached_draft_exists on a draft you did not expect

Search the transcript and past sessions for a `draft_id` in that channel or thread. If an agent
made it, follow the v2 steps. If none did, the draft is Q's own unsent text: never ask Q to delete
it. Ask where your draft should go: Q's own DM, a thread, or after Q sends their text.

## Do not

- Retry the draft call or loop on the error.
- Post a throwaway message or v2 with `slack_send_message` to clear a draft. That publishes it.
- Drive the Slack app or web client to delete a draft unless Q asks. Q works in that window, and
  input there collides with their typing.
