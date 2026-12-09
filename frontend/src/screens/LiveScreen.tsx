import { useEffect, useState } from "react";
import { toast } from "sonner";
import { Activity, Copy, ExternalLink, ListChecks, Play, Square, TimerOff, UserPen } from "lucide-react";
import {
  EndLiveSession,
  EndOtherLiveSession,
  OpenLivePage,
  OpenLiveProfilePage,
  RefreshLiveStream,
  ReopenLiveSelection,
  StopLiveWaiting,
} from "../../wailsjs/go/main/App";
import { main } from "../../wailsjs/go/models";
import { BrowserOpenURL, ClipboardSetText } from "../../wailsjs/runtime";
import { Badge, Button, Callout, Card, PageHeader, Stat } from "../ui";
import type { Tone } from "../ui";
import { useApp } from "../state/AppContext";
import { formatBytes, formatDateTime, formatTimeAgo, liveRelevant } from "../state/format";
import ConfirmationModal from "../components/ConfirmationModal";

const STATE_CHIPS: Record<string, { tone: Tone; label: string }> = {
  off: { tone: "neutral", label: "Off" },
  idle: { tone: "neutral", label: "Idle" },
  unavailable: { tone: "warning", label: "Unavailable" },
  live: { tone: "success", label: "Live" },
  paused: { tone: "warning", label: "Paused" },
  resuming: { tone: "brand", label: "Resuming" },
  ending: { tone: "brand", label: "Ending" },
  finalizing: { tone: "brand", label: "Finalizing" },
  awaiting_selection: { tone: "gold", label: "Waiting for your pick" },
  fallback: { tone: "warning", label: "Normal upload" },
};

// The profile's Twitch name (GET /live/config `stream`). Logs broadcast either way; the viewer page
// reads the name on each load, so a fixed name shows without restarting the session.
const STREAM_NOTICE: Record<string, string> = {
  missing: "No Twitch channel on your profile — add it to show your stream next to your live logs.",
  invalid: "Your profile's Twitch name isn't a valid channel — fix it to show your stream.",
};
const STREAM_NO_RESTART = "No need to restart the live session.";

const IDLE_TEXT = "Live logging starts by itself when you raid on a supported realm (WotLK only for now).";

export function liveChip(state: string | undefined): { tone: Tone; label: string } {
  return STATE_CHIPS[state ?? "off"] ?? { tone: "neutral", label: state || "Off" };
}

async function copyLink(url: string) {
  try {
    // Wails' clipboard first; the browser one when the runtime says no.
    if (!(await ClipboardSetText(url))) await navigator.clipboard.writeText(url);
    toast.success("Live link copied");
  } catch {
    try {
      await navigator.clipboard.writeText(url);
      toast.success("Live link copied");
    } catch (err) {
      toast.error("Could not copy the link", { description: String(err) });
    }
  }
}

function LinkRow({ label, url }: { label: string; url: string }) {
  return (
    <div className="flex items-center gap-2">
      <span className="w-24 shrink-0 text-xs text-muted-foreground">{label}</span>
      <input
        readOnly
        aria-label={label}
        value={url}
        onFocus={(event) => event.currentTarget.select()}
        className="h-8 min-w-0 flex-1 rounded-control border border-border bg-input px-2 font-mono text-xs text-foreground"
      />
      <Button size="sm" variant="outline" onClick={() => void copyLink(url)}><Copy className="size-3.5" aria-hidden /> Copy</Button>
    </div>
  );
}

export function LiveScreen() {
  const { live, refreshLive, siteUrl, server, servers, setScreen } = useApp();
  // Which button is waiting on Go: only that one shows the spinner.
  const [busy, setBusy] = useState<string | null>(null);
  const [confirm, setConfirm] = useState<string | null>(null);
  const [confirmOther, setConfirmOther] = useState(false);

  // live_status is sent when the state, detail or guard changes and every 2 s while the byte counters
  // move; this poll only keeps the "last confirmed" age fresh.
  useEffect(() => {
    refreshLive();
    const timer = window.setInterval(refreshLive, 5000);
    return () => window.clearInterval(timer);
  }, [refreshLive]);

  // The Twitch notice is re-read each time this screen opens (the player may just have fixed it).
  useEffect(() => {
    RefreshLiveStream()
      .catch(() => undefined)
      .finally(refreshLive);
  }, [refreshLive]);

  const state = live?.state ?? "off";
  const canEnd = state === "live" || state === "paused" || state === "resuming";

  // The warning is moot once the session can no longer be ended.
  useEffect(() => {
    if (!canEnd) setConfirm(null);
  }, [canEnd]);

  function run(key: string, action: Promise<unknown>, failure: string) {
    setBusy(key);
    action
      .catch((err: unknown) => toast.error(failure, { description: String(err) }))
      .finally(() => {
        setBusy(null);
        refreshLive();
      });
  }

  function end(force: boolean) {
    setBusy(force ? "end-force" : "end");
    EndLiveSession(force)
      .then((result: main.LiveEndResult) => {
        if (result.needsConfirm) {
          setConfirm(result.warning || "The game has not finished writing this raid. End the live session anyway?");
        } else {
          setConfirm(null);
          toast.info("Ending the live session");
        }
      })
      .catch((err: unknown) => toast.error("Could not end the live session", { description: String(err) }))
      .finally(() => {
        setBusy(null);
        refreshLive();
      });
  }

  function endOther(sessionId: string) {
    setConfirmOther(false);
    setBusy("end-other");
    EndOtherLiveSession(sessionId)
      .then(() => toast.info("Ended the other session — starting here"))
      .catch((err: unknown) => toast.error("Could not end the other session", { description: String(err) }))
      .finally(() => {
        setBusy(null);
        refreshLive();
      });
  }

  const chip = liveChip(state);
  const streamNotice = live?.stream ? STREAM_NOTICE[live.stream.status] : undefined;
  const otherSessionId = state === "unavailable" ? live?.otherSessionId : undefined;
  const handoffs = live?.handoffs ?? [];
  const hasSession = !!live?.viewerUrl || handoffs.some((handoff) => !!handoff.viewerUrl);
  // The callout below says it (with the button), so the card does not repeat it.
  const detail = live?.otherSessionId && state === "unavailable" ? "" : live?.detail || (state === "idle" ? IDLE_TEXT : "");
  const shown = liveRelevant(live);
  // The live session's realm is the Default server from Settings (the same value, as saved by Go).
  const serverLabel = !server ? "not set" : servers.find((option) => option.value === server)?.label || server.replace(/_/g, " ");

  return (
    <div className="space-y-4">
      <PageHeader
        title="Live logging"
        description="Streams your combat log while you raid so you can follow it on the live page."
        action={(
          <button type="button" className="inline-flex items-center gap-1 text-xs font-medium text-brand-text hover:underline" onClick={() => BrowserOpenURL(`${siteUrl}/live-faq`)}>
            Live logging FAQ <ExternalLink className="size-3" aria-hidden />
          </button>
        )}
      />

      <p className="text-sm text-muted-foreground">
        Live logging uses your Default server: <span className="font-medium text-foreground">{serverLabel}</span>. If that's not the realm you raid on, change it in{" "}
        <button type="button" className="font-medium text-brand-text hover:underline" onClick={() => setScreen("settings")}>Settings</button> before raiding.
      </p>

      {!live || !shown ? (
        <Callout>Live logging is off. Turn it on in Settings.</Callout>
      ) : (
        <>
          {!live.enabled && (
            <Callout>Live logging is off. This session is still being finished; turn it on again in Settings to start new ones.</Callout>
          )}
          {!live.fallbackAutoUpload && (
            <p className="text-xs text-muted-foreground">Auto-upload is not on for this account: if a live session fails, upload the raid by hand from the Upload screen.</p>
          )}
          {live.guardReason && (
            <Callout
              tone="warning"
              action={live.canStopWaiting ? (
                <Button size="sm" variant="outline" busy={busy === "stop"} disabled={busy !== null} onClick={() => run("stop", StopLiveWaiting(), "Could not stop waiting")}>
                  <TimerOff className="size-3.5" aria-hidden /> Stop waiting
                </Button>
              ) : undefined}
            >
              {live.guardReason}
            </Callout>
          )}

          {streamNotice && live.stream && (
            <Callout
              action={live.stream.profileUrl ? (
                <Button size="sm" variant="outline" busy={busy === "profile"} disabled={busy !== null} onClick={() => run("profile", OpenLiveProfilePage(), "Could not open your profile")}>
                  <UserPen className="size-3.5" aria-hidden /> Edit profile
                </Button>
              ) : undefined}
            >
              {streamNotice} {STREAM_NO_RESTART}
            </Callout>
          )}

          {otherSessionId && (
            <Callout
              tone="warning"
              action={(
                <Button size="sm" variant="primary" busy={busy === "end-other"} disabled={busy !== null} onClick={() => setConfirmOther(true)}>
                  <Play className="size-3.5" aria-hidden /> End the other session and start here
                </Button>
              )}
            >
              You already have a live session running on another PC.
            </Callout>
          )}
          <ConfirmationModal
            isOpen={confirmOther && !!otherSessionId}
            title="End the other session?"
            message="The live session on your other PC ends now and its report is built from what it already sent. This PC then starts a new live session."
            confirmText="End it and start here"
            cancelText="Keep it"
            isDestructive
            onConfirm={() => otherSessionId && endOther(otherSessionId)}
            onCancel={() => setConfirmOther(false)}
          />

          {confirm && (
            <Callout
              tone="danger"
              action={(
                <div className="flex gap-2">
                  <Button size="sm" variant="ghost" onClick={() => setConfirm(null)}>Keep live</Button>
                  <Button size="sm" variant="destructive" busy={busy === "end-force"} disabled={busy !== null} onClick={() => end(true)}>End anyway</Button>
                </div>
              )}
            >
              {confirm}
            </Callout>
          )}

          <Card>
            <div className="flex flex-wrap items-center justify-between gap-4">
              <div className="min-w-0">
                <p className="flex flex-wrap items-center gap-2 font-medium">
                  <Activity className="size-4 text-brand-text" aria-hidden /> Live session <Badge tone={chip.tone}>{chip.label}</Badge>
                </p>
                {detail && <p className="mt-0.5 text-sm text-muted-foreground">{detail}</p>}
              </div>
              <div className="flex flex-wrap gap-2">
                {state === "awaiting_selection" && (
                  <Button size="sm" variant="primary" busy={busy === "choose"} disabled={busy !== null} onClick={() => run("choose", ReopenLiveSelection(), "Could not open the raid picker")}>
                    <ListChecks className="size-3.5" aria-hidden /> Choose raids
                  </Button>
                )}
                <Button size="sm" variant="outline" disabled={!hasSession || busy !== null} onClick={() => run("open", OpenLivePage(), "Could not open the live page")}>
                  <ExternalLink className="size-3.5" aria-hidden /> Open live page
                </Button>
                <Button size="sm" variant="destructive" disabled={!canEnd || (busy !== null && busy !== "end")} busy={busy === "end"} onClick={() => end(false)}>
                  <Square className="size-3.5" aria-hidden /> End live session
                </Button>
              </div>
            </div>
            {(live.viewerUrl || handoffs.some((handoff) => handoff.viewerUrl)) && (
              <div className="mt-4 space-y-2 border-t border-border pt-4">
                {live.viewerUrl && <LinkRow label="Live page" url={live.viewerUrl} />}
                {handoffs.filter((handoff) => handoff.viewerUrl && handoff.viewerUrl !== live.viewerUrl).map((handoff) => (
                  <LinkRow key={handoff.sessionId} label="Finishing" url={handoff.viewerUrl!} />
                ))}
              </div>
            )}
          </Card>

          {live.sessionId && (
            <div className="grid gap-4 sm:grid-cols-2 md:grid-cols-4">
              {live.server && <Card><Stat label="Server" value={live.server} /></Card>}
              {formatDateTime(live.startedAt) && <Card><Stat label="Started" value={formatDateTime(live.startedAt)} /></Card>}
              <Card><Stat label="Sent" value={formatBytes(live.bytesSent)} /></Card>
              {formatTimeAgo(live.lastAckAt) && <Card><Stat label="Last confirmed" value={formatTimeAgo(live.lastAckAt)} /></Card>}
            </div>
          )}
          {live.sessionId && live.backlogBytes > 0 && (
            <p className="text-xs text-muted-foreground">{formatBytes(live.backlogBytes)} still waiting to be sent.</p>
          )}
        </>
      )}
    </div>
  );
}
