# Parked issues — native uploader

Known, **non-urgent** issues for this repo that were found but deliberately not fixed now. Reviewed in the weekly re-analysis of code changes; a backlog, not instructions and not a blocker.

**Entry format** (newest first): `- YYYY-MM-DD — issue. Where: file/function. Why parked: reason. Next step: what to check or decide.`

**During the weekly review:** fix it (and delete the entry), re-park it with an updated reason, or delete it if it no longer applies.

## Entries
- 2026-12-09 — When a stale live session is ended from another PC ("End the other session and start here"), a finalize that then needs a raid pick (AWAITING_SELECTION) shows its picker only on the PC that started the session; the PC that ended it never sees it. Where: `live_session.go` `EndOtherLiveSession` and the live picker flow (`live_instances_ready`). Why parked: owner chose to park it (rare: needs a stale session plus a multi-instance finalize; the pick reopens on the original PC). Next step: let the ending PC fetch and show the other session's pick, or pick automatically when only one raid has bosses.
- 2026-12-08 — A raid picker event (`auto_upload_instances_ready` or `live_instances_ready`) that arrives while another picker is open replaces it without abandoning it, so the open (manual or auto) pick is silently dropped. A live pick itself is never lost: it reopens at every app start and from the Live panel. Where: `frontend/src/state/AppContext.tsx` picker event handlers (`setInstanceFlow`). Why parked: owner chose to park it (pre-existing pattern, needs a manual upload to overlap a finalize; doesn't affect live logging). Next step: queue pickers, or hold the new one until the open one closes.
- 2026-12-07 — Live logging: when the auto-upload tail is before a live session's start (the 256 MiB backlog cap, or no tail split found), the tail isn't moved after the session is FINALIZED, so auto-upload later re-sends the whole live session (the server drops the duplicate fights, but the raid is processed twice). No data is lost. Where: `live_session.go` `resolveHandoff`. Why parked: owner chose to park it (testers only, no loss). Next step: advance the tail to `StartOffset` and upload only the gap.
