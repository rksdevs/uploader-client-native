import { useCallback, useEffect, useMemo, useState } from "react";
import { LogIn, RefreshCw, Users } from "lucide-react";
import { toast } from "sonner";
import { ApplyGuildRoster, ListMyGuilds, PreviewGuildRoster, ScanGuildExports } from "../../wailsjs/go/main/App";
import { main } from "../../wailsjs/go/models";
import { Badge, Button, Callout, Card, Modal, Select, Stat } from "../ui";
import { useApp } from "../state/AppContext";

// Guild roster sync: reads the addon's guild export from SavedVariables (read only) and sends it
// through the site's roster-sync dry-run / apply. Nothing is sent until Preview; Apply needs a
// preview and a confirmation. SavedVariables are re-read on open and on Refresh only.

function formatExportedAt(unix: number): string {
  return new Date(unix * 1000).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

function ageLabel(days: number): string {
  if (days <= 0) return "today";
  return days === 1 ? "1 day ago" : `${days} days ago`;
}

function ChangeList({ title, rows, describe }: { title: string; rows: main.GuildRosterChange[]; describe: (row: main.GuildRosterChange) => string }) {
  if (rows.length === 0) return null;
  return (
    <details className="rounded-control border border-border">
      <summary className="cursor-pointer px-3 py-2 text-sm font-medium">{title} ({rows.length})</summary>
      <ul className="max-h-48 divide-y divide-border overflow-y-auto border-t border-border text-xs">
        {rows.map((row) => (
          <li key={row.name} className="flex flex-wrap justify-between gap-x-3 px-3 py-1.5">
            <span className="font-medium">{row.name}</span>
            <span className="text-muted-foreground">{describe(row)}</span>
          </li>
        ))}
      </ul>
    </details>
  );
}

export function GuildRosterCard() {
  const { wowDirectory, account, signIn } = useApp();
  const [scan, setScan] = useState<main.GuildExportScan | null>(null);
  const [scanning, setScanning] = useState(false);
  const [exportId, setExportId] = useState("");
  const [guilds, setGuilds] = useState<main.MyGuildsResult | null>(null);
  const [guildId, setGuildId] = useState(0);
  const [showAllGuilds, setShowAllGuilds] = useState(false);
  const [preview, setPreview] = useState<main.GuildRosterPreview | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [markDeparted, setMarkDeparted] = useState(false);
  const [applying, setApplying] = useState(false);
  const [applyError, setApplyError] = useState("");

  const signedInWithSession = !!account?.signedIn && account.source === "session";
  const selected = useMemo(() => scan?.exports?.find((entry) => entry.id === exportId), [scan, exportId]);

  const rescan = useCallback(() => {
    setScanning(true);
    setPreview(null);
    setApplyError("");
    ScanGuildExports()
      .then((result) => {
        setScan(result);
        setExportId((current) => (result.exports?.some((entry) => entry.id === current) ? current : result.exports?.[0]?.id ?? ""));
      })
      .catch((err: unknown) => toast.error("Could not read the addon's saved data", { description: String(err) }))
      .finally(() => setScanning(false));
  }, []);

  useEffect(() => {
    rescan();
  }, [rescan, wowDirectory]);

  // Guilds for the selected export (same realm first). Only asked for once signed in.
  useEffect(() => {
    setGuilds(null);
    setGuildId(0);
    setPreview(null);
    setApplyError("");
    setShowAllGuilds(false);
    if (!selected || !signedInWithSession) return;
    let cancelled = false;
    ListMyGuilds(selected.realm, selected.guildName)
      .then((result) => {
        if (cancelled) return;
        setGuilds(result);
        const best = result.guilds?.find((g) => g.realmMatch && g.nameMatch) ?? result.guilds?.filter((g) => g.realmMatch)[0];
        setGuildId(best?.id ?? 0);
      })
      .catch((err: unknown) => !cancelled && setGuilds(main.MyGuildsResult.createFrom({ status: "error", message: String(err), guilds: [] })));
    return () => {
      cancelled = true;
    };
  }, [selected, signedInWithSession]);

  const allGuilds = guilds?.guilds ?? [];
  const sameRealm = allGuilds.filter((g) => g.realmMatch);
  const visibleGuilds = showAllGuilds || sameRealm.length === 0 ? allGuilds : sameRealm;

  function runPreview() {
    if (!selected || !guildId) return;
    setPreviewing(true);
    setPreview(null);
    setApplyError("");
    PreviewGuildRoster(selected.id, guildId)
      .then(setPreview)
      .catch((err: unknown) => setPreview(main.GuildRosterPreview.createFrom({ status: "error", message: String(err) })))
      .finally(() => setPreviewing(false));
  }

  function runApply() {
    if (!selected || !guildId) return;
    setApplying(true);
    setApplyError("");
    ApplyGuildRoster(selected.id, guildId, markDeparted)
      .then((result) => {
        if (result.status === "ok") {
          setConfirming(false);
          setPreview(null);
          setMarkDeparted(false);
          toast.success("Guild roster synced", {
            description: `${result.newAdded} added, ${result.updated} updated${result.markedLeft ? `, ${result.markedLeft} marked left` : ""}.`,
          });
        } else {
          setApplyError(result.message || "Could not apply the roster.");
          if (result.status === "preview_required") setPreview(null);
        }
      })
      .catch((err: unknown) => setApplyError(String(err)))
      .finally(() => setApplying(false));
  }

  const previewOk = preview?.status === "ok";
  const noChanges = previewOk && preview.summary.new === 0 && preview.summary.updated === 0 && preview.summary.departed === 0;

  return (
    <Card
      title="Guild roster"
      icon={<Users className="size-4" aria-hidden />}
      action={(
        <Button size="sm" variant="ghost" onClick={rescan} busy={scanning}>
          <RefreshCw className="size-3.5" aria-hidden /> Refresh
        </Button>
      )}
    >
      <div className="space-y-3">
        <p className="text-xs text-muted-foreground">
          Sends the guild export saved by the WoW Logs Addon to your guild on the site. In game: open the Guild roster, run <span className="font-mono">/wla exportguild</span>, then <span className="font-mono">/reload</span> (WoW only saves it on reload or logout).
        </p>

        {scan && scan.status !== "ok" && (
          <Callout tone={scan.status === "error" ? "danger" : "warning"}>{scan.message}</Callout>
        )}
        {scan?.warnings?.map((warning) => (
          <p key={warning} className="text-xs text-warning">{warning}</p>
        ))}

        {scan?.status === "ok" && (
          <>
            <div className="grid gap-3 md:grid-cols-2">
              <label className="space-y-1 text-xs text-muted-foreground">
                Export
                <Select value={exportId} onChange={(event) => setExportId(event.target.value)} disabled={previewing || applying}>
                  {scan.exports.map((entry) => (
                    <option key={entry.id} value={entry.id}>
                      {entry.guildName} - {entry.realm}{scan.exports.some((other) => other.id !== entry.id && other.guildName === entry.guildName && other.realm === entry.realm) ? ` (${entry.account})` : ""}
                    </option>
                  ))}
                </Select>
              </label>
              {selected && (
                <div className="flex flex-wrap items-center gap-x-8 gap-y-2">
                  <Stat label="Members" value={selected.memberCount} />
                  <Stat label="Exported" value={<span title={formatExportedAt(selected.exportedAt)}>{ageLabel(selected.ageDays)}</span>} />
                </div>
              )}
            </div>
            {selected && (
              <p className="text-xs text-muted-foreground">
                Exported {formatExportedAt(selected.exportedAt)} on account {selected.account}. Realm: <span className="font-mono">{selected.realm}</span>.
              </p>
            )}
            {selected?.stale && (
              <Callout tone="warning">
                This export is {selected.ageDays} days old (over {scan.staleAfterDays}). Run <span className="font-mono">/wla exportguild</span> in game, then <span className="font-mono">/reload</span> and press Refresh to send a current roster.
              </Callout>
            )}

            {!signedInWithSession ? (
              <Callout
                action={<Button size="sm" variant="primary" onClick={signIn}><LogIn className="size-3.5" aria-hidden /> Sign in</Button>}
              >
                {account?.signedIn
                  ? "Guild sync needs you to sign in with your wow-logs account; a pasted API token cannot manage guilds."
                  : "Sign in with your wow-logs account to pick your guild and sync the roster."}
              </Callout>
            ) : guilds?.status && guilds.status !== "ok" ? (
              <Callout tone={guilds.status === "unauthorized" ? "warning" : "danger"}>{guilds.message}</Callout>
            ) : guilds ? (
              <div className="space-y-2">
                <label className="block space-y-1 text-xs text-muted-foreground">
                  Site guild
                  <Select value={guildId || ""} onChange={(event) => { setGuildId(Number(event.target.value)); setPreview(null); setApplyError(""); }} disabled={previewing || applying || visibleGuilds.length === 0}>
                    <option value="">{visibleGuilds.length === 0 ? "No guilds found on your account" : "Choose a guild"}</option>
                    {visibleGuilds.map((g) => (
                      <option key={g.id} value={g.id}>{g.name} - {g.serverName}{g.realmMatch ? "" : " (other realm)"}</option>
                    ))}
                  </Select>
                </label>
                {sameRealm.length > 0 && sameRealm.length < allGuilds.length && (
                  <label className="flex items-center gap-2 text-xs text-muted-foreground">
                    <input type="checkbox" checked={showAllGuilds} onChange={(event) => setShowAllGuilds(event.target.checked)} />
                    Show guilds on other realms too
                  </label>
                )}
                {sameRealm.length === 0 && allGuilds.length > 0 && (
                  <p className="text-xs text-warning">None of your guilds are on {selected?.realm}. The site will refuse a realm mismatch.</p>
                )}
                <div className="flex flex-wrap gap-2">
                  <Button size="sm" variant="outline" onClick={runPreview} busy={previewing} disabled={!guildId || applying}>Preview changes</Button>
                </div>
              </div>
            ) : (
              <p className="text-xs text-muted-foreground">Loading your guilds...</p>
            )}
          </>
        )}

        {preview && !previewOk && (
          <Callout tone={preview.status === "unauthorized" ? "warning" : "danger"}>
            <span className="block font-medium">
              {preview.status === "forbidden" ? "Not allowed" : preview.status === "realm_mismatch" ? "Realm mismatch" : preview.status === "unauthorized" ? "Signed out" : "Preview failed"}
            </span>
            {preview.message}
          </Callout>
        )}

        {previewOk && selected && (
          <div className="space-y-3 rounded-card border border-border p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-sm font-semibold">Preview (nothing has been changed yet)</h3>
              {!preview.guildNameMatch && <Badge tone="warning">Guild name differs</Badge>}
            </div>
            {!preview.guildNameMatch && (
              <p className="text-xs text-warning">The export is for "{selected.guildName}", which is not the name of the site guild you chose. Check you picked the right one.</p>
            )}
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              <Stat label="New" value={preview.summary.new} />
              <Stat label="Rank changes" value={preview.summary.updated} />
              <Stat label="Unchanged" value={preview.summary.existing} />
              <Stat label="Not in export" value={preview.summary.departed} />
            </div>
            <ChangeList title="New members" rows={preview.new} describe={(r) => [r.class, r.level ? `L${r.level}` : "", r.rankName].filter(Boolean).join(" · ")} />
            <ChangeList
              title="Rank changes"
              rows={preview.updated}
              describe={(r) => (r.wasMarkedLeft ? "returns" : r.previousRankName ? `${r.previousRankName} → ${r.rankName}` : r.rankName ?? "")}
            />
            <ChangeList title="Not in the export" rows={preview.departed} describe={() => "stays unless you mark them as left"} />
            {preview.truncated && <p className="text-xs text-muted-foreground">Lists show the first 200 of each; the counts above are complete.</p>}
            {noChanges && <p className="text-sm text-muted-foreground">The site already matches this export.</p>}
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="primary" onClick={() => { setApplyError(""); setConfirming(true); }} disabled={applying}>Apply to site...</Button>
            </div>
          </div>
        )}
      </div>

      {confirming && previewOk && selected && (
        <Modal title="Apply guild roster?" onClose={applying ? undefined : () => setConfirming(false)}>
          <div className="space-y-3 text-sm">
            <p>
              This updates <span className="font-semibold">{visibleGuilds.find((g) => g.id === guildId)?.name ?? "the guild"}</span> on the site with the roster exported {ageLabel(selected.ageDays)}:
              {" "}{preview.summary.new} new, {preview.summary.updated} rank changes.
            </p>
            {preview.summary.departed > 0 && (
              <label className="flex items-start gap-2 text-xs">
                <input type="checkbox" className="mt-0.5" checked={markDeparted} onChange={(event) => setMarkDeparted(event.target.checked)} disabled={applying} />
                <span>Also mark the {preview.summary.departed} members who are not in this export as left (off by default; nobody is removed otherwise).</span>
              </label>
            )}
            {selected.stale && <p className="text-xs text-warning">This export is {selected.ageDays} days old.</p>}
            {applyError && <p className="text-xs text-destructive">{applyError}</p>}
            <div className="flex justify-end gap-2">
              <Button size="sm" variant="ghost" onClick={() => setConfirming(false)} disabled={applying}>Cancel</Button>
              <Button size="sm" variant="primary" onClick={runApply} busy={applying}>Apply</Button>
            </div>
          </div>
        </Modal>
      )}
    </Card>
  );
}
