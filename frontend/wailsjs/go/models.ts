export namespace main {
	
	export class AddonDatasetSync {
	    dataset: string;
	    label: string;
	    rows: number;
	    realm?: string;
	    season?: number;
	    syncedAt: string;
	
	    static createFrom(source: any = {}) {
	        return new AddonDatasetSync(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.dataset = source["dataset"];
	        this.label = source["label"];
	        this.rows = source["rows"];
	        this.realm = source["realm"];
	        this.season = source["season"];
	        this.syncedAt = source["syncedAt"];
	    }
	}
	export class AddonStatus {
	    wowDirectory: string;
	    folderFound: boolean;
	    addonInstalled: boolean;
	    installedVersion?: string;
	    latestVersion?: string;
	    updateAvailable: boolean;
	    autoUpdate: boolean;
	    updateNotice?: string;
	    updateError?: string;
	    updateBlocked?: string;
	    downloadUrl: string;
	    datasets: AddonDatasetSync[];
	
	    static createFrom(source: any = {}) {
	        return new AddonStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.wowDirectory = source["wowDirectory"];
	        this.folderFound = source["folderFound"];
	        this.addonInstalled = source["addonInstalled"];
	        this.installedVersion = source["installedVersion"];
	        this.latestVersion = source["latestVersion"];
	        this.updateAvailable = source["updateAvailable"];
	        this.autoUpdate = source["autoUpdate"];
	        this.updateNotice = source["updateNotice"];
	        this.updateError = source["updateError"];
	        this.updateBlocked = source["updateBlocked"];
	        this.downloadUrl = source["downloadUrl"];
	        this.datasets = this.convertValues(source["datasets"], AddonDatasetSync);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class AsCopyRequest {
	    indexes: number[];
	    includeAddon: boolean;
	    includeStats: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AsCopyRequest(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.indexes = source["indexes"];
	        this.includeAddon = source["includeAddon"];
	        this.includeStats = source["includeStats"];
	    }
	}
	export class AsCopyResult {
	    dir: string;
	    files: string[];
	    runs: number;
	    addonRuns: number;
	    statsRuns: number;
	
	    static createFrom(source: any = {}) {
	        return new AsCopyResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.dir = source["dir"];
	        this.files = source["files"];
	        this.runs = source["runs"];
	        this.addonRuns = source["addonRuns"];
	        this.statsRuns = source["statsRuns"];
	    }
	}
	export class AsKnownRun {
	    index: number;
	    publicId: string;
	
	    static createFrom(source: any = {}) {
	        return new AsKnownRun(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.index = source["index"];
	        this.publicId = source["publicId"];
	    }
	}
	export class AsLocations {
	    logPath: string;
	    addonPath: string;
	    statsPath: string;
	    copiesDir: string;
	    logFound: boolean;
	    addonFound: boolean;
	    statsFound: boolean;
	    addonChosen: boolean;
	    statsChosen: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AsLocations(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.logPath = source["logPath"];
	        this.addonPath = source["addonPath"];
	        this.statsPath = source["statsPath"];
	        this.copiesDir = source["copiesDir"];
	        this.logFound = source["logFound"];
	        this.addonFound = source["addonFound"];
	        this.statsFound = source["statsFound"];
	        this.addonChosen = source["addonChosen"];
	        this.statsChosen = source["statsChosen"];
	    }
	}
	export class AsRunMatch {
	    index: number;
	    addon: boolean;
	    stats: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AsRunMatch(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.index = source["index"];
	        this.addon = source["addon"];
	        this.stats = source["stats"];
	    }
	}
	export class AsScanResult {
	    path: string;
	    runs: review.Run[];
	    matches: AsRunMatch[];
	    addonPath: string;
	    statsPath: string;
	    addonRuns: number;
	    statsRuns: number;
	    addonError: string;
	    statsError: string;
	    minActiveMs: number;
	    gameRunning: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AsScanResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.runs = this.convertValues(source["runs"], review.Run);
	        this.matches = this.convertValues(source["matches"], AsRunMatch);
	        this.addonPath = source["addonPath"];
	        this.statsPath = source["statsPath"];
	        this.addonRuns = source["addonRuns"];
	        this.statsRuns = source["statsRuns"];
	        this.addonError = source["addonError"];
	        this.statsError = source["statsError"];
	        this.minActiveMs = source["minActiveMs"];
	        this.gameRunning = source["gameRunning"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class AsUploadRequest {
	    indexes: number[];
	    private: boolean;
	    heroName: string;
	    sendAddon: boolean;
	    sendStats: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AsUploadRequest(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.indexes = source["indexes"];
	        this.private = source["private"];
	        this.heroName = source["heroName"];
	        this.sendAddon = source["sendAddon"];
	        this.sendStats = source["sendStats"];
	    }
	}
	export class AsUploadedRun {
	    publicId: string;
	
	    static createFrom(source: any = {}) {
	        return new AsUploadedRun(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.publicId = source["publicId"];
	    }
	}
	export class AsUploadStatus {
	    id: number;
	    status: string;
	    errorCode: string;
	    runsCreated: number;
	    runsDuplicate: number;
	    runsSkippedQuota: number;
	    addonIgnored: boolean;
	    runs: AsUploadedRun[];
	
	    static createFrom(source: any = {}) {
	        return new AsUploadStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.status = source["status"];
	        this.errorCode = source["errorCode"];
	        this.runsCreated = source["runsCreated"];
	        this.runsDuplicate = source["runsDuplicate"];
	        this.runsSkippedQuota = source["runsSkippedQuota"];
	        this.addonIgnored = source["addonIgnored"];
	        this.runs = this.convertValues(source["runs"], AsUploadedRun);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class CombatLogFileActivity {
	    fileExists: boolean;
	    currentSize: number;
	    baselineSize: number;
	    pendingBytes: number;
	    hasPendingChanges: boolean;
	    lastModified?: string;
	    lastModifiedUnix?: number;
	    lastLinePreview?: string;
	    wowRunning: boolean;
	    wowClosedReady: boolean;
	    wowClosedDetail?: string;
	    fileStable: boolean;
	
	    static createFrom(source: any = {}) {
	        return new CombatLogFileActivity(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.fileExists = source["fileExists"];
	        this.currentSize = source["currentSize"];
	        this.baselineSize = source["baselineSize"];
	        this.pendingBytes = source["pendingBytes"];
	        this.hasPendingChanges = source["hasPendingChanges"];
	        this.lastModified = source["lastModified"];
	        this.lastModifiedUnix = source["lastModifiedUnix"];
	        this.lastLinePreview = source["lastLinePreview"];
	        this.wowRunning = source["wowRunning"];
	        this.wowClosedReady = source["wowClosedReady"];
	        this.wowClosedDetail = source["wowClosedDetail"];
	        this.fileStable = source["fileStable"];
	    }
	}
	export class AutoUploadWatcherStatus {
	    running: boolean;
	    status: string;
	    detail?: string;
	    lastStagingBytes?: number;
	    lastStagingAt?: string;
	    stagingPath?: string;
	    fileActivity: CombatLogFileActivity;
	
	    static createFrom(source: any = {}) {
	        return new AutoUploadWatcherStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.running = source["running"];
	        this.status = source["status"];
	        this.detail = source["detail"];
	        this.lastStagingBytes = source["lastStagingBytes"];
	        this.lastStagingAt = source["lastStagingAt"];
	        this.stagingPath = source["stagingPath"];
	        this.fileActivity = this.convertValues(source["fileActivity"], CombatLogFileActivity);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class AutoUploadSettingsResponse {
	    enabled: boolean;
	    defaultServer: string;
	    deviceId: string;
	    hasBaseline: boolean;
	    baselineEstablishedAt?: string;
	    tailFingerprint?: string[];
	    logDirectory: string;
	    hasApiToken: boolean;
	    canEnable: boolean;
	    serverAllowed: boolean;
	    blockReason?: string;
	    watcher: AutoUploadWatcherStatus;
	    minimizeToTray: boolean;
	
	    static createFrom(source: any = {}) {
	        return new AutoUploadSettingsResponse(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.enabled = source["enabled"];
	        this.defaultServer = source["defaultServer"];
	        this.deviceId = source["deviceId"];
	        this.hasBaseline = source["hasBaseline"];
	        this.baselineEstablishedAt = source["baselineEstablishedAt"];
	        this.tailFingerprint = source["tailFingerprint"];
	        this.logDirectory = source["logDirectory"];
	        this.hasApiToken = source["hasApiToken"];
	        this.canEnable = source["canEnable"];
	        this.serverAllowed = source["serverAllowed"];
	        this.blockReason = source["blockReason"];
	        this.watcher = this.convertValues(source["watcher"], AutoUploadWatcherStatus);
	        this.minimizeToTray = source["minimizeToTray"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class BaselinePreview {
	    lines: string[];
	    baselineEstablishedAt: string;
	    sourceFileSize: number;
	    lastByteOffset: number;
	    message: string;
	
	    static createFrom(source: any = {}) {
	        return new BaselinePreview(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.lines = source["lines"];
	        this.baselineEstablishedAt = source["baselineEstablishedAt"];
	        this.sourceFileSize = source["sourceFileSize"];
	        this.lastByteOffset = source["lastByteOffset"];
	        this.message = source["message"];
	    }
	}
	
	export class DesktopAccount {
	    signedIn: boolean;
	    source: string;
	    tokenType: string;
	    isPremium: boolean;
	    reason?: string;
	    userName?: string;
	    avatarUrl?: string;
	
	    static createFrom(source: any = {}) {
	        return new DesktopAccount(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.signedIn = source["signedIn"];
	        this.source = source["source"];
	        this.tokenType = source["tokenType"];
	        this.isPremium = source["isPremium"];
	        this.reason = source["reason"];
	        this.userName = source["userName"];
	        this.avatarUrl = source["avatarUrl"];
	    }
	}
	export class DesktopSettings {
	    minimizeToTray: boolean;
	    startWithWindows: boolean;
	    desktopNotifications: boolean;
	
	    static createFrom(source: any = {}) {
	        return new DesktopSettings(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.minimizeToTray = source["minimizeToTray"];
	        this.startWithWindows = source["startWithWindows"];
	        this.desktopNotifications = source["desktopNotifications"];
	    }
	}
	export class GuildExportInfo {
	    id: string;
	    account: string;
	    guildName: string;
	    realm: string;
	    exportedAt: number;
	    memberCount: number;
	    ageDays: number;
	    stale: boolean;
	
	    static createFrom(source: any = {}) {
	        return new GuildExportInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.account = source["account"];
	        this.guildName = source["guildName"];
	        this.realm = source["realm"];
	        this.exportedAt = source["exportedAt"];
	        this.memberCount = source["memberCount"];
	        this.ageDays = source["ageDays"];
	        this.stale = source["stale"];
	    }
	}
	export class GuildExportScan {
	    status: string;
	    message?: string;
	    exports: GuildExportInfo[];
	    warnings: string[];
	    staleAfterDays: number;
	
	    static createFrom(source: any = {}) {
	        return new GuildExportScan(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.status = source["status"];
	        this.message = source["message"];
	        this.exports = this.convertValues(source["exports"], GuildExportInfo);
	        this.warnings = source["warnings"];
	        this.staleAfterDays = source["staleAfterDays"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class GuildRosterApplyResult {
	    status: string;
	    message?: string;
	    newAdded: number;
	    updated: number;
	    skipped: number;
	    markedLeft: number;
	
	    static createFrom(source: any = {}) {
	        return new GuildRosterApplyResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.status = source["status"];
	        this.message = source["message"];
	        this.newAdded = source["newAdded"];
	        this.updated = source["updated"];
	        this.skipped = source["skipped"];
	        this.markedLeft = source["markedLeft"];
	    }
	}
	export class GuildRosterChange {
	    name: string;
	    class?: string;
	    level?: number;
	    rankName?: string;
	    previousRankName?: string;
	    wasMarkedLeft?: boolean;
	
	    static createFrom(source: any = {}) {
	        return new GuildRosterChange(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.class = source["class"];
	        this.level = source["level"];
	        this.rankName = source["rankName"];
	        this.previousRankName = source["previousRankName"];
	        this.wasMarkedLeft = source["wasMarkedLeft"];
	    }
	}
	export class GuildRosterSummary {
	    new: number;
	    updated: number;
	    existing: number;
	    departed: number;
	    total: number;
	
	    static createFrom(source: any = {}) {
	        return new GuildRosterSummary(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.new = source["new"];
	        this.updated = source["updated"];
	        this.existing = source["existing"];
	        this.departed = source["departed"];
	        this.total = source["total"];
	    }
	}
	export class GuildRosterPreview {
	    status: string;
	    message?: string;
	    code?: string;
	    exportId: string;
	    guildId: number;
	    guildNameMatch: boolean;
	    summary: GuildRosterSummary;
	    new: GuildRosterChange[];
	    updated: GuildRosterChange[];
	    departed: GuildRosterChange[];
	    truncated: boolean;
	
	    static createFrom(source: any = {}) {
	        return new GuildRosterPreview(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.status = source["status"];
	        this.message = source["message"];
	        this.code = source["code"];
	        this.exportId = source["exportId"];
	        this.guildId = source["guildId"];
	        this.guildNameMatch = source["guildNameMatch"];
	        this.summary = this.convertValues(source["summary"], GuildRosterSummary);
	        this.new = this.convertValues(source["new"], GuildRosterChange);
	        this.updated = this.convertValues(source["updated"], GuildRosterChange);
	        this.departed = this.convertValues(source["departed"], GuildRosterChange);
	        this.truncated = source["truncated"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class HistoryEntry {
	    preprocessId: number;
	    source: string;
	    serverName: string;
	    raids: string[];
	    bosses: string[];
	    startedAt: string;
	    durationMs: number;
	    status: string;
	    message?: string;
	    logIds: number[];
	    unlisted?: boolean;
	    retryPath?: string;
	
	    static createFrom(source: any = {}) {
	        return new HistoryEntry(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.preprocessId = source["preprocessId"];
	        this.source = source["source"];
	        this.serverName = source["serverName"];
	        this.raids = source["raids"];
	        this.bosses = source["bosses"];
	        this.startedAt = source["startedAt"];
	        this.durationMs = source["durationMs"];
	        this.status = source["status"];
	        this.message = source["message"];
	        this.logIds = source["logIds"];
	        this.unlisted = source["unlisted"];
	        this.retryPath = source["retryPath"];
	    }
	}
	export class InstancePreview {
	    loggedBy: string;
	    bosses: string[];
	    formattedStartTime: string;
	    formattedEndTime: string;
	    detectedServerName?: string;
	    detectedGuidPrefix?: string;
	
	    static createFrom(source: any = {}) {
	        return new InstancePreview(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.loggedBy = source["loggedBy"];
	        this.bosses = source["bosses"];
	        this.formattedStartTime = source["formattedStartTime"];
	        this.formattedEndTime = source["formattedEndTime"];
	        this.detectedServerName = source["detectedServerName"];
	        this.detectedGuidPrefix = source["detectedGuidPrefix"];
	    }
	}
	export class Instance {
	    name: string;
	    encounterStartTime: string;
	    startMs: number;
	    endMs: number;
	    lineStart: number;
	    lineEnd: number;
	    serverName?: string;
	    serverVerified?: boolean;
	    unlisted?: boolean;
	    preview?: InstancePreview;
	
	    static createFrom(source: any = {}) {
	        return new Instance(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.encounterStartTime = source["encounterStartTime"];
	        this.startMs = source["startMs"];
	        this.endMs = source["endMs"];
	        this.lineStart = source["lineStart"];
	        this.lineEnd = source["lineEnd"];
	        this.serverName = source["serverName"];
	        this.serverVerified = source["serverVerified"];
	        this.unlisted = source["unlisted"];
	        this.preview = this.convertValues(source["preview"], InstancePreview);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class LiveEndResult {
	    ended: boolean;
	    needsConfirm: boolean;
	    warning?: string;
	
	    static createFrom(source: any = {}) {
	        return new LiveEndResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.ended = source["ended"];
	        this.needsConfirm = source["needsConfirm"];
	        this.warning = source["warning"];
	    }
	}
	export class LiveHandoffStatus {
	    sessionId: string;
	    viewerUrl?: string;
	    status: string;
	    endReason?: string;
	    preprocessId?: number;
	    finalLogIds?: number[];
	    lastError?: string;
	    finalizeOutcome?: string;
	    picked?: boolean;
	
	    static createFrom(source: any = {}) {
	        return new LiveHandoffStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.sessionId = source["sessionId"];
	        this.viewerUrl = source["viewerUrl"];
	        this.status = source["status"];
	        this.endReason = source["endReason"];
	        this.preprocessId = source["preprocessId"];
	        this.finalLogIds = source["finalLogIds"];
	        this.lastError = source["lastError"];
	        this.finalizeOutcome = source["finalizeOutcome"];
	        this.picked = source["picked"];
	    }
	}
	export class LiveStreamInfo {
	    status: string;
	    channel?: string;
	    profileUrl?: string;
	
	    static createFrom(source: any = {}) {
	        return new LiveStreamInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.status = source["status"];
	        this.channel = source["channel"];
	        this.profileUrl = source["profileUrl"];
	    }
	}
	export class LiveStatus {
	    enabled: boolean;
	    state: string;
	    detail?: string;
	    sessionId?: string;
	    viewerUrl?: string;
	    server?: string;
	    serverStatus?: string;
	    startedAt?: string;
	    bytesSent: number;
	    backlogBytes: number;
	    lastAckAt?: string;
	    lastGrowthAt?: string;
	    flushSeen: boolean;
	    wowRunning: boolean;
	    fallbackAutoUpload: boolean;
	    guardReason?: string;
	    canStopWaiting: boolean;
	    handoffs?: LiveHandoffStatus[];
	    stream?: LiveStreamInfo;
	    otherSessionId?: string;
	
	    static createFrom(source: any = {}) {
	        return new LiveStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.enabled = source["enabled"];
	        this.state = source["state"];
	        this.detail = source["detail"];
	        this.sessionId = source["sessionId"];
	        this.viewerUrl = source["viewerUrl"];
	        this.server = source["server"];
	        this.serverStatus = source["serverStatus"];
	        this.startedAt = source["startedAt"];
	        this.bytesSent = source["bytesSent"];
	        this.backlogBytes = source["backlogBytes"];
	        this.lastAckAt = source["lastAckAt"];
	        this.lastGrowthAt = source["lastGrowthAt"];
	        this.flushSeen = source["flushSeen"];
	        this.wowRunning = source["wowRunning"];
	        this.fallbackAutoUpload = source["fallbackAutoUpload"];
	        this.guardReason = source["guardReason"];
	        this.canStopWaiting = source["canStopWaiting"];
	        this.handoffs = this.convertValues(source["handoffs"], LiveHandoffStatus);
	        this.stream = this.convertValues(source["stream"], LiveStreamInfo);
	        this.otherSessionId = source["otherSessionId"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class MergeFile {
	    path: string;
	    name: string;
	    sizeBytes: number;
	    firstMs: number;
	    lastMs: number;
	    bosses: string[];
	    realms: string[];
	    header?: string;
	    error?: string;
	
	    static createFrom(source: any = {}) {
	        return new MergeFile(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.name = source["name"];
	        this.sizeBytes = source["sizeBytes"];
	        this.firstMs = source["firstMs"];
	        this.lastMs = source["lastMs"];
	        this.bosses = source["bosses"];
	        this.realms = source["realms"];
	        this.header = source["header"];
	        this.error = source["error"];
	    }
	}
	export class MergeLink {
	    gapMs: number;
	    overlap: boolean;
	    nextDay: boolean;
	
	    static createFrom(source: any = {}) {
	        return new MergeLink(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.gapMs = source["gapMs"];
	        this.overlap = source["overlap"];
	        this.nextDay = source["nextDay"];
	    }
	}
	export class MergePlan {
	    files: MergeFile[];
	    links: MergeLink[];
	    bosses: string[];
	    totalBytes: number;
	    activeMs: number;
	    spanMs: number;
	    multiDay: boolean;
	    warnings: string[];
	    canMerge: boolean;
	
	    static createFrom(source: any = {}) {
	        return new MergePlan(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.files = this.convertValues(source["files"], MergeFile);
	        this.links = this.convertValues(source["links"], MergeLink);
	        this.bosses = source["bosses"];
	        this.totalBytes = source["totalBytes"];
	        this.activeMs = source["activeMs"];
	        this.spanMs = source["spanMs"];
	        this.multiDay = source["multiDay"];
	        this.warnings = source["warnings"];
	        this.canMerge = source["canMerge"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class SiteGuildOption {
	    id: number;
	    name: string;
	    serverName: string;
	    realmMatch: boolean;
	    nameMatch: boolean;
	
	    static createFrom(source: any = {}) {
	        return new SiteGuildOption(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.name = source["name"];
	        this.serverName = source["serverName"];
	        this.realmMatch = source["realmMatch"];
	        this.nameMatch = source["nameMatch"];
	    }
	}
	export class MyGuildsResult {
	    status: string;
	    message?: string;
	    guilds: SiteGuildOption[];
	
	    static createFrom(source: any = {}) {
	        return new MyGuildsResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.status = source["status"];
	        this.message = source["message"];
	        this.guilds = this.convertValues(source["guilds"], SiteGuildOption);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class PreprocessResponse {
	    message: string;
	    preprocessId: number;
	    instances: Instance[];
	    autoQueued: boolean;
	    hasMultipleDetectedServers: boolean;
	    viewLogURL: string;
	
	    static createFrom(source: any = {}) {
	        return new PreprocessResponse(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.message = source["message"];
	        this.preprocessId = source["preprocessId"];
	        this.instances = this.convertValues(source["instances"], Instance);
	        this.autoQueued = source["autoQueued"];
	        this.hasMultipleDetectedServers = source["hasMultipleDetectedServers"];
	        this.viewLogURL = source["viewLogURL"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class UpdateInfo {
	    available: boolean;
	    required: boolean;
	    current: string;
	    version: string;
	    notes?: string;
	
	    static createFrom(source: any = {}) {
	        return new UpdateInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.available = source["available"];
	        this.required = source["required"];
	        this.current = source["current"];
	        this.version = source["version"];
	        this.notes = source["notes"];
	    }
	}
	export class UploadPreview {
	    path: string;
	    exists: boolean;
	    sizeBytes: number;
	    modifiedAt?: string;
	    hasPrevious: boolean;
	    newBytes: number;
	    wowRunning: boolean;
	    tooLarge: boolean;
	
	    static createFrom(source: any = {}) {
	        return new UploadPreview(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.exists = source["exists"];
	        this.sizeBytes = source["sizeBytes"];
	        this.modifiedAt = source["modifiedAt"];
	        this.hasPrevious = source["hasPrevious"];
	        this.newBytes = source["newBytes"];
	        this.wowRunning = source["wowRunning"];
	        this.tooLarge = source["tooLarge"];
	    }
	}
	export class UploadRequest {
	    path: string;
	    logDirectory: string;
	    serverName: string;
	    unlisted: boolean;
	    newContentOnly: boolean;
	
	    static createFrom(source: any = {}) {
	        return new UploadRequest(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.logDirectory = source["logDirectory"];
	        this.serverName = source["serverName"];
	        this.unlisted = source["unlisted"];
	        this.newContentOnly = source["newContentOnly"];
	    }
	}
	export class UploaderServer {
	    id: number;
	    value: string;
	    label: string;
	
	    static createFrom(source: any = {}) {
	        return new UploaderServer(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.value = source["value"];
	        this.label = source["label"];
	    }
	}

}

export namespace review {
	
	export class Spell {
	    name: string;
	    damage: number;
	
	    static createFrom(source: any = {}) {
	        return new Spell(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.damage = source["damage"];
	    }
	}
	export class Run {
	    index: number;
	    start: string;
	    end: string;
	    activeMs: number;
	    lines: number;
	    hits: number;
	    kills: number;
	    damage: number;
	    petDamage: number;
	    taken: number;
	    dps: number;
	    topSpells: Spell[];
	    endReason: string;
	    inferred: boolean;
	    fingerprint: string;
	
	    static createFrom(source: any = {}) {
	        return new Run(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.index = source["index"];
	        this.start = source["start"];
	        this.end = source["end"];
	        this.activeMs = source["activeMs"];
	        this.lines = source["lines"];
	        this.hits = source["hits"];
	        this.kills = source["kills"];
	        this.damage = source["damage"];
	        this.petDamage = source["petDamage"];
	        this.taken = source["taken"];
	        this.dps = source["dps"];
	        this.topSpells = this.convertValues(source["topSpells"], Spell);
	        this.endReason = source["endReason"];
	        this.inferred = source["inferred"];
	        this.fingerprint = source["fingerprint"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}

}

