pragma Singleton
pragma ComponentBehavior: Bound

import QtQuick
import Quickshell
import Quickshell.Io
import qs.Common
import qs.Services
import "../Common/ThreadSearch.js" as ThreadSearch
import "../Common/ArchiveHistory.js" as ArchiveHistory
import "../Common/Labels.js" as Labels

// NOTE: responses may arrive out of order (the daemon dispatches each
// request on its own goroutine so long-running calls like the OAuth
// complete don't block the connection); the pendingRequests map keyed by
// id handles that.

// Bridge to the dmail daemon over its unix IPC socket, mirroring
// dankcalendar's DankCalService: one request/response connection with a
// pending-callback map, one subscription connection for daemon events.
// All reads and mutations go over IPC (the HTTP API stays for scripting).
Singleton {
    id: root

    readonly property var log: Log.scoped("DankMailService")

    readonly property string socketPath: {
        const env = Quickshell.env("DMAIL_SOCKET");
        if (env && env !== "")
            return env;
        const runtime = Quickshell.env("XDG_RUNTIME_DIR");
        return (runtime && runtime !== "" ? runtime : "/tmp") + "/duxmail.sock";
    }

    property bool connected: false
    property bool connecting: false
    property bool subscribed: false
    property int apiVersion: 0
    property var capabilities: []
    property string daemonVersion: ""
    property string daemonCommit: ""
    property string daemonBuildTime: ""
    property var mcpStatus: null
    property var defaultMailStatus: null

    property var accounts: []
    property var threads: []
    property var drafts: []
    property var currentThread: null
    property var currentDraft: null
    property bool threadsLoading: false
    property bool draftsLoading: false
    property bool threadsHasMore: false
    property var _threadSearch: null
    property bool dndEnabled: false
    // Triage filters (drive refreshThreads).
    property bool filterUnread: false
    property bool filterStarred: false
    property bool filterArchived: false
    property bool filterSnoozed: false
    property string filterAccount: ""
    // Provider label view ("SPAM" for the spam-review tab; "" = inbox).
    property string filterLabel: ""
    // User label view, by NAME (merged across accounts; "" = none). The
    // daemon resolves the name to each account's label ID.
    property string filterLabelName: ""
    // searchQuery sweeps the whole local cache (subject/sender/snippet/
    // body); empty = normal inbox view. Full-history search continues in
    // the webmail via openWebSearch.
    property string searchQuery: ""

    onSearchQueryChanged: { invalidateThreadSearch(); refreshDrafts(false); }
    onFilterUnreadChanged: invalidateThreadSearch()
    onFilterStarredChanged: invalidateThreadSearch()
    onFilterArchivedChanged: { invalidateThreadSearch(); resetArchiveHistory(); }
    onFilterSnoozedChanged: invalidateThreadSearch()
    onFilterAccountChanged: { invalidateThreadSearch(); resetArchiveHistory(); refreshDrafts(true); }
    onFilterLabelNameChanged: { invalidateThreadSearch(); resetArchiveHistory(); }
    onFilterLabelChanged: {
        invalidateThreadSearch();
        resetArchiveHistory();
        if (filterLabel === "DRAFTS")
            refreshDrafts(true);
    }

    // ---- labels ---------------------------------------------------------
    // labels.list result as sent by the daemon (LabelView rows).
    property var labelCatalogRaw: []
    // Same rows restricted to accounts whose provider has the labels
    // capability (Labels.accountHasLabels is the single capability check).
    readonly property var labelCatalog: Labels.gateCatalog(labelCatalogRaw, accounts)
    readonly property bool labelsAvailable: accounts.some(a => Labels.accountHasLabels(a))
    readonly property var labelAccounts: accounts.filter(a => Labels.accountHasLabels(a))
    // account id -> [{background, text}] from labels.palette.
    property var labelPalettes: ({})

    readonly property int unreadTotal: {
        let n = 0;
        for (const a of accounts)
            n += a.unread || 0;
        return n;
    }

    readonly property var accountPalette: ["#7287fd", "#f38ba8", "#a6e3a1", "#fab387", "#cba6f7", "#94e2d5", "#f9e2af", "#89dceb"]

    property var accountIdentities: ({})

    function loadIdentities(accountId, callback) {
        if (!accountId || accountId === "") {
            if (callback)
                callback([]);
            return;
        }
        sendRequest("accounts.identities", { "account": accountId }, resp => {
            const list = (!resp.error && Array.isArray(resp.result)) ? resp.result : [];
            const next = Object.assign({}, accountIdentities);
            next[accountId] = list;
            accountIdentities = next;
            if (callback)
                callback(list);
        });
    }

    function accountColor(accountId) {
        for (let i = 0; i < accounts.length; i++) {
            if (accounts[i].id === accountId)
                return accountPalette[i % accountPalette.length];
        }
        return accountPalette[0];
    }

    function accountHasCapability(accountId, cap) {
        for (let i = 0; i < accounts.length; i++) {
            if (accounts[i].id === accountId) {
                const caps = accounts[i].capabilities;
                if (!Array.isArray(caps))
                    return true;
                return caps.indexOf(cap) !== -1;
            }
        }
        return false;
    }

    function composeAccounts() {
        const out = [];
        for (let i = 0; i < accounts.length; i++) {
            const caps = accounts[i].capabilities;
            if (!Array.isArray(caps) || caps.indexOf("compose") !== -1)
                out.push(accounts[i]);
        }
        return out;
    }

    function anyAccountCanCompose() {
        return composeAccounts().length > 0;
    }

    function accountEmail(accountId) {
        for (const a of accounts) {
            if (a.id === accountId)
                return a.email;
        }
        return "";
    }

    function decodeMimeWords(str) {
        if (!str)
            return "";
        return String(str).replace(/=\?([^?]+)\?([qQbB])\?([^?]*)\?=/g, (match, charset, enc, text) => {
            if (enc.toUpperCase() === "Q") {
                const qText = text.replace(/_/g, " ").replace(/=([0-9A-Fa-f]{2})/g, (_, hex) => "%" + hex);
                try {
                    return decodeURIComponent(qText);
                } catch (e) {
                    return text;
                }
            }
            if (enc.toUpperCase() === "B") {
                try {
                    return Qt.atob(text);
                } catch (e) {
                    return text;
                }
            }
            return match;
        });
    }

    // parseAddress splits an RFC-style display string ('"Ada L." <a@x>')
    // into {name, email}; bare addresses land in email with empty name.
    function parseAddress(raw) {
        if (!raw)
            return {
                "name": "",
                "email": ""
            };
        const decoded = decodeMimeWords(raw);
        const m = decoded.match(/^\s*"?([^"<]*?)"?\s*<([^>]+)>\s*$/);
        if (m)
            return {
                "name": m[1].replace(/^"+|"+$/g, "").trim(),
                "email": m[2].trim()
            };
        const cleaned = decoded.replace(/^<|>$/g, "").trim();
        return {
            "name": "",
            "email": cleaned
        };
    }

    function formatAddressFull(raw) {
        const a = parseAddress(raw);
        if (a.name !== "" && a.email !== "" && a.name.toLowerCase() !== a.email.toLowerCase())
            return a.name + " <" + a.email + ">";
        return a.email || a.name;
    }

    function copyText(text) {
        if (!text || String(text).trim() === "")
            return;
        const val = String(text).trim();
        try {
            Quickshell.clipboardText = val;
        } catch (e) {}
        Quickshell.execDetached(["sh", "-c", "if command -v dms >/dev/null 2>&1; then dms cl copy \"$1\"; elif command -v wl-copy >/dev/null 2>&1; then printf '%s' \"$1\" | wl-copy; fi", "sh", val]);
    }

    function openExternalUrl(url) {
        if (!url || String(url).trim() === "")
            return;
        const target = String(url).trim();
        if (connected) {
            sendRequest("ui.openUrl", { "url": target }, resp => {
                if (resp && resp.error)
                    Quickshell.execDetached(["xdg-open", target]);
            });
        } else {
            Quickshell.execDetached(["xdg-open", target]);
        }
    }

    function listDirectory(dirPath, showHidden, callback) {
        sendRequest("fs.list", {
            "path": dirPath || "",
            "showHidden": !!showHidden
        }, resp => {
            if (callback)
                callback(resp);
        });
    }

    // displayName favors the human name, falling back to the address.
    function displayName(raw) {
        const a = parseAddress(raw);
        return a.name !== "" ? a.name : a.email;
    }

    // senderColor: stable per-sender avatar color (Gmail-style), hashed
    // over the display string.
    readonly property var senderPalette: ["#7287fd", "#f38ba8", "#a6e3a1", "#fab387", "#cba6f7", "#94e2d5", "#f9e2af", "#89dceb", "#f2cdcd", "#b4befe"]

    function senderColor(raw) {
        const s = displayName(raw);
        let h = 0;
        for (let i = 0; i < s.length; i++)
            h = (h * 31 + s.charCodeAt(i)) & 0x7fffffff;
        return senderPalette[h % senderPalette.length];
    }

    function senderInitial(raw) {
        const s = displayName(raw);
        return s.length > 0 ? s[0].toUpperCase() : "?";
    }

    // Account wizard data (guides/presets served by the daemon, dcal
    // pattern).
    property var gmailSetupSteps: []
    property string gmailDefaultClientId: ""
    property bool gmailHasDefaultCreds: false
    property var microsoftSetupSteps: []
    property string microsoftDefaultClientId: ""
    property bool microsoftHasDefaultCreds: false
    property var imapPresets: []
    property var jmapPresets: []

    // Daemon settings (notification actions, snooze default, chained
    // policies) — live-updated via settings.set.
    property var settingsData: ({})

    property var pendingRequests: ({})
    property int requestCounter: 0

    signal connectionStateChanged
    signal windowActionRequested(string action)
    signal composeRequested(var payload)
    signal editDraftRequested(string draftId)
    signal showThreadRequested(int threadId)
    signal replyThreadRequested(int threadId)
    signal opFailed(string opType, string error)

    Component.onCompleted: socketProbe.running = true

    // Reprobe while the daemon is down so the UI self-heals.
    Timer {
        id: probeRetry
        interval: 3000
        repeat: false
        onTriggered: socketProbe.running = true
    }

    Process {
        id: socketProbe
        command: ["test", "-S", root.socketPath]
        running: false
        onExited: code => {
            if (code === 0) {
                root.connectSocket();
            } else {
                probeRetry.restart();
            }
        }
    }

    function connectSocket() {
        if (connected || connecting)
            return;
        connecting = true;
        requestSocket.connected = true;
    }

    DankSocket {
        id: requestSocket
        path: root.socketPath
        connected: false

        onConnectionStateChanged: ready => {
            if (ready) {
                root.connected = true;
                root.connecting = false;
                root.connectionStateChanged();
                subscribeSocket.connected = true;
                root.refreshAll();
            } else {
                root.connected = false;
                root.connecting = false;
                root.daemonVersion = "";
                root.daemonCommit = "";
                root.daemonBuildTime = "";
                root.mcpStatus = null;
                root.defaultMailStatus = null;
                root.pendingRequests = {};
                if (root._archiveHistory) root._archiveHistory.reset("", false);
                if (root._threadSearch)
                    root._threadSearch.reset();
                root.connectionStateChanged();
                probeRetry.restart();
            }
        }

        parser: SplitParser {
            onRead: line => {
                if (!line || line.length === 0)
                    return;
                let response;
                try {
                    response = JSON.parse(line);
                } catch (e) {
                    root.log.warn("bad response", line.substring(0, 200));
                    return;
                }
                root._handleResponse(response);
            }
        }
    }

    DankSocket {
        id: subscribeSocket
        path: root.socketPath
        connected: false

        onConnectionStateChanged: ready => {
            root.subscribed = ready;
            if (ready)
                subscribeSocket.send({
                    "id": root._nextId(),
                    "method": "subscribe"
                });
        }

        parser: SplitParser {
            onRead: line => {
                if (!line || line.length === 0)
                    return;
                let event;
                try {
                    event = JSON.parse(line);
                } catch (e) {
                    return;
                }
                root._handleEvent(event);
            }
        }
    }

    function _nextId() {
        requestCounter++;
        return requestCounter;
    }

    function _handleResponse(response) {
        // First line of every connection is the capabilities handshake.
        if (response.apiVersion !== undefined) {
            apiVersion = response.apiVersion;
            capabilities = response.features || [];
            return;
        }
        const cb = pendingRequests[response.id];
        if (cb) {
            delete pendingRequests[response.id];
            cb(response);
        }
    }

    function _handleEvent(event) {
        switch (event.topic) {
        case "threads.changed":
        case "unread.changed":
        case "snooze.woke":
            refreshDebounce.restart();
            break;
        case "account.auth":
        case "accounts.changed":
            refreshAccounts();
            refreshLabels(false);
            refreshMCPStatus();
            refreshDebounce.restart();
            break;
        case "mcp.changed":
            refreshMCPStatus();
            break;
        case "labels.changed":
            refreshLabels(false);
            break;
        case "dnd.changed":
            dndEnabled = !!(event.payload && event.payload.enabled);
            break;
        case "settings.changed":
            refreshSettings();
            break;
        case "ui.show":
            windowActionRequested("show");
            break;
        case "ui.toggle":
            windowActionRequested("toggle");
            break;
        case "ui.compose":
            windowActionRequested("show");
            composeRequested(event.payload || null);
            break;
        case "ui.editDraft":
            windowActionRequested("show");
            if (event.payload && event.payload.id !== undefined)
                editDraftRequested(String(event.payload.id));
            break;
        case "drafts.changed":
            refreshDrafts(false);
            break;
        case "ui.showThread":
            windowActionRequested("show");
            if (event.payload && event.payload.id !== undefined)
                showThreadRequested(event.payload.id);
            break;
        case "ui.replyThread":
            windowActionRequested("show");
            if (event.payload && event.payload.id !== undefined)
                replyThreadRequested(event.payload.id);
            break;
        case "op.failed":
            {
                const p = event.payload || {};
                opFailed(p.opType || "", p.error || "");
                refreshDebounce.restart();
                break;
            }
        }
    }

    Timer {
        id: refreshDebounce
        interval: 300
        repeat: false
        onTriggered: {
            root.refreshAccounts();
            root.refreshThreads();
            root.reloadCurrentThread();
        }
    }

    function sendRequest(method, params, callback) {
        if (!connected) {
            if (callback)
                callback({
                    "error": "not connected to dmail daemon"
                });
            return;
        }
        const id = _nextId();
        if (callback)
            pendingRequests[id] = callback;
        requestSocket.send({
            "id": id,
            "method": method,
            "params": params || {}
        });
    }

    // ---- reads ---------------------------------------------------------

    function refreshAll() {
        resetArchiveHistory();
        refreshAccounts();
        refreshLabels(false);
        refreshThreads();
        refreshDrafts(true);
        refreshDnd();
        refreshGmailSetupSteps();
        refreshMicrosoftSetupSteps();
        refreshSettings();
        refreshStatus();
        refreshMCPStatus();
        refreshDefaultMailStatus();
    }

    function refreshDrafts(remote) {
        if (!connected)
            return;
        draftsLoading = true;
        const params = {
            "remote": !!remote
        };
        if (filterAccount !== "")
            params.account = filterAccount;
        if (searchQuery !== "")
            params.query = searchQuery;
        sendRequest("drafts.list", params, resp => {
            draftsLoading = false;
            if (resp.error) {
                log.warn("drafts.list:", resp.error);
                return;
            }
            drafts = resp.result || [];
            if (currentDraft) {
                let found = null;
                for (let i = 0; i < drafts.length; i++) {
                    if (drafts[i].id === currentDraft.id) {
                        found = drafts[i];
                        break;
                    }
                }
                currentDraft = found;
            }
        });
    }

    function saveDraft(params, callback) {
        sendRequest("drafts.save", params, resp => {
            if (resp.error) {
                log.warn("drafts.save:", resp.error);
                if (callback)
                    callback(resp);
                return;
            }
            refreshDrafts(false);
            if (callback)
                callback(resp);
        });
    }

    function deleteDraft(id, callback) {
        sendRequest("drafts.delete", {
            "id": id
        }, resp => {
            if (resp.error)
                log.warn("drafts.delete:", resp.error);
            if (currentDraft && currentDraft.id === id)
                currentDraft = null;
            refreshDrafts(false);
            if (callback)
                callback(resp);
        });
    }

    function refreshSettings() {
        sendRequest("settings.get", null, resp => {
            if (!resp.error && resp.result)
                settingsData = resp.result;
        });
    }

    function refreshStatus() {
        sendRequest("system.status", null, resp => {
            if (resp.error || !resp.result)
                return;
            daemonVersion = resp.result.version || "";
            daemonCommit = resp.result.commit || "";
            daemonBuildTime = resp.result.buildTime || "";
            if (resp.result.dnd !== undefined)
                dndEnabled = !!resp.result.dnd;
        });
    }

    function refreshMCPStatus() {
        sendRequest("mcp.status", null, resp => {
            if (resp.error || !resp.result)
                return;
            mcpStatus = resp.result;
        });
    }

    function refreshDefaultMailStatus() {
        sendRequest("system.defaultMail", null, resp => {
            if (resp.error || !resp.result)
                return;
            defaultMailStatus = resp.result;
        });
    }

    function setDefaultMailApp(callback) {
        sendRequest("system.setDefaultMail", {}, resp => {
            if (!resp.error && resp.result)
                defaultMailStatus = resp.result;
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    function _googleClientParams(clientId, clientSecret, jsonPath) {
        if (jsonPath && jsonPath.trim() !== "") {
            return {
                "clientJsonPath": jsonPath.trim()
            };
        }
        if (clientId && clientId.trim().startsWith("{")) {
            return {
                "clientJson": clientId
            };
        }
        if ((clientId && clientId.trim() !== "") || (clientSecret && clientSecret.trim() !== "")) {
            return {
                "clientId": (clientId || "").trim(),
                "clientSecret": (clientSecret || "").trim()
            };
        }
        return {};
    }

    function setupMCPAgentClient(clientId, clientSecret, jsonPath, callback) {
        const params = _googleClientParams(clientId, clientSecret, jsonPath);
        sendRequest("mcp.auth.setup", params, resp => {
            if (!resp.error && resp.result)
                mcpStatus = resp.result;
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    function startMCPAuthFlow(callback) {
        sendRequest("mcp.auth.start", {}, resp => {
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    function completeMCPAuthFlow(state, callback) {
        sendRequest("mcp.auth.complete", {
            "state": state
        }, resp => {
            if (!resp.error && resp.result && resp.result.status)
                mcpStatus = resp.result.status;
            else if (!resp.error)
                refreshMCPStatus();
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    function testMCPAuth(email, callback) {
        const params = email && email.trim() !== "" ? { "email": email.trim() } : {};
        sendRequest("mcp.auth.test", params, resp => {
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    function logoutMCPAuth(ref, callback) {
        sendRequest("mcp.auth.logout", {
            "ref": ref
        }, resp => {
            if (!resp.error && resp.result)
                mcpStatus = resp.result;
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    // updateSettings sends a partial patch; the daemon merges, persists
    // and republishes.
    function updateSettings(patch, callback) {
        sendRequest("settings.set", patch, resp => {
            if (!resp.error && resp.result)
                settingsData = resp.result;
            if (callback)
                callback(resp);
        });
    }

    function refreshAccounts() {
        sendRequest("accounts.list", null, resp => {
            if (resp.error) {
                log.warn("accounts.list:", resp.error);
                return;
            }
            accounts = resp.result || [];
        });
    }

    // threads.list params: the mailbox filters plus, in a label view, the
    // label scope (labelName, or account + label ID) and "not inbox-only".
    // Kept apart from threadFilterParams, which scripts/test-thread-search.cjs
    // evaluates in isolation.
    function listParams() {
        const params = threadFilterParams();
        if (filterLabelName !== "") {
            params.inbox = false;
            Object.assign(params, Labels.viewParams(labelCatalog, filterLabelName, filterAccount));
        }
        return params;
    }

    function threadFilterParams() {
        const params = {
            // Starred and Snoozed are mailbox-wide views. Keeping inbox=true
            // would hide snoozed or archived-starred threads.
            "inbox": searchQuery === "" && filterLabel === "" && !filterStarred && !filterArchived && !filterSnoozed
        };
        if (searchQuery !== "")
            params.query = searchQuery;
        if (filterLabel === "SENT")
            params.sent = true;
        else if (filterLabel !== "" && searchQuery === "")
            params.label = filterLabel;
        if (filterUnread)
            params.unread = true;
        if (filterStarred)
            params.starred = true;
        if (filterArchived)
            params.archived = true;
        if (filterSnoozed)
            params.snoozed = true;
        if (filterAccount !== "")
            params.account = filterAccount;
        return params;
    }

    function threadSearchController() {
        if (!_threadSearch)
            _threadSearch = ThreadSearch.create(
                (params, callback) => root.sendRequest("threads.list", params, callback),
                rows => { root.threads = rows; },
                (loading, more) => {
                    root.threadsLoading = loading;
                    root.threadsHasMore = more;
                },
                error => root.log.warn("threads.list:", error));
        return _threadSearch;
    }

    function invalidateThreadSearch() {
        threadSearchController().setFilters(listParams());
    }

    function refreshThreads() {
        threadSearchController().refresh(listParams());
    }

    property var _archiveHistory: null
    property bool archiveLoading: false
    property bool archiveHasMore: false
    property string archiveWarning: ""
    property bool archiveUnsupported: false

    function archiveHistoryController() {
        if (!_archiveHistory)
            _archiveHistory = ArchiveHistory.create(
                (params, callback) => {
                    if (root.filterLabelName !== "") {
                        // account is replaced by the label view's own scoping.
                        const p = Object.assign({}, params);
                        delete p.account;
                        Object.assign(p, Labels.viewParams(root.labelCatalog, root.filterLabelName, root.filterAccount));
                        root.sendRequest("threads.fetchLabel", p, callback);
                        return;
                    }
                    root.sendRequest(root.filterLabel === "SENT" ? "threads.fetchSent" : "threads.fetchArchived", params, callback);
                },
                (loading, more, warning, unsupported) => {
                    root.archiveLoading = loading;
                    root.archiveHasMore = more;
                    root.archiveWarning = warning;
                    root.archiveUnsupported = unsupported;
                    if (warning) root.log.warn("threads.fetch (history):", warning);
                }, () => root.refreshThreads(), { ttlMs: 5 * 60 * 1000 });
        return _archiveHistory;
    }

    function archiveViewKey() {
        if (filterLabelName !== "")
            return "label:" + filterLabelName;
        if (filterLabel === "SENT")
            return "sent";
        if (filterArchived)
            return "archived";
        return "";
    }

    function resetArchiveHistory(force) {
        const viewKey = archiveViewKey();
        archiveHistoryController().reset(filterAccount, connected && viewKey !== "", viewKey, !!force);
    }

    function loadArchiveHistory() {
        archiveHistoryController().load();
    }

    function loadMoreThreads() {
        threadSearchController().loadMore();
    }

    function loadThread(id, markRead) {
        sendRequest("threads.get", {
            "id": id
        }, resp => {
            if (resp.error) {
                log.warn("threads.get:", resp.error);
                return;
            }
            currentThread = resp.result;
            if (markRead)
                sendRequest("threads.previewOpened", {
                    "id": id
                }, null);
        });
    }

    function reloadCurrentThread() {
        if (currentThread)
            loadThread(currentThread.id, false);
    }

    // ---- triage ops (optimistic on the daemon side) ---------------------

    function _op(method, ids) {
        sendRequest(method, {
            "ids": ids
        }, resp => {
            if (resp.error)
                opFailed(method, resp.error);
            refreshDebounce.restart();
        });
    }

    function markRead(ids) {
        _op("ops.markRead", ids);
    }
    function markUnread(ids) {
        _op("ops.markUnread", ids);
    }
    function star(ids) {
        _op("ops.star", ids);
    }
    function unstar(ids) {
        _op("ops.unstar", ids);
    }
    function archive(ids) {
        _op("ops.archive", ids);
    }
    function unarchive(ids) {
        _op("ops.unarchive", ids);
    }
    // "Not spam": rescue threads from the spam folder back to the inbox.
    function unspam(ids) {
        _op("ops.unspam", ids);
    }
    // Move threads to the spam folder.
    function spam(ids) {
        _op("ops.spam", ids);
    }
    function trash(ids) {
        _op("ops.trash", ids);
    }

    // ---- labels ----------------------------------------------------------

    function refreshLabels(remote) {
        if (!connected)
            return;
        sendRequest("labels.list", remote ? { "refresh": true } : {}, resp => {
            if (resp.error) {
                log.warn("labels.list:", resp.error);
                return;
            }
            labelCatalogRaw = resp.result || [];
            // A deleted label leaves its view empty: fall back to the inbox.
            if (filterLabelName !== "" && !Labels.nameExists(labelCatalog, filterLabelName))
                filterLabelName = "";
        });
    }

    // Apply/remove labels on threads. add/remove hold label NAMES (the
    // daemon resolves them per thread account).
    function opLabel(ids, add, remove, callback) {
        const params = { "ids": ids };
        if (add && add.length > 0)
            params.add = add;
        if (remove && remove.length > 0)
            params.remove = remove;
        sendRequest("ops.label", params, resp => {
            if (resp.error)
                opFailed("ops.label", resp.error);
            refreshDebounce.restart();
            if (callback)
                callback(resp);
        });
    }

    function createLabel(accountId, name, colorBg, colorText, callback) {
        const params = { "account": accountId, "name": name };
        if (colorBg)
            params.colorBg = colorBg;
        if (colorText)
            params.colorText = colorText;
        sendRequest("labels.create", params, resp => {
            if (resp.error)
                log.warn("labels.create:", resp.error);
            else
                refreshLabels(false);
            if (callback)
                callback(resp);
        });
    }

    // fields: any of {name, colorBg, colorText}.
    function updateLabel(accountId, id, fields, callback) {
        const params = Object.assign({ "account": accountId, "id": id }, fields);
        sendRequest("labels.update", params, resp => {
            if (resp.error)
                log.warn("labels.update:", resp.error);
            else
                refreshLabels(false);
            if (callback)
                callback(resp);
        });
    }

    function deleteLabel(accountId, id, callback) {
        sendRequest("labels.delete", { "account": accountId, "id": id }, resp => {
            if (resp.error)
                log.warn("labels.delete:", resp.error);
            else {
                refreshLabels(false);
                refreshDebounce.restart();
            }
            if (callback)
                callback(resp);
        });
    }

    // Allowed (background, text) pairs of an account; cached.
    function loadLabelPalette(accountId, callback) {
        if (labelPalettes[accountId]) {
            if (callback)
                callback(labelPalettes[accountId]);
            return;
        }
        sendRequest("labels.palette", { "account": accountId }, resp => {
            if (resp.error) {
                log.warn("labels.palette:", resp.error);
                return;
            }
            const next = Object.assign({}, labelPalettes);
            next[accountId] = resp.result || [];
            labelPalettes = next;
            if (callback)
                callback(next[accountId]);
        });
    }

    // Flip "Always sync" for one label: the catalog flips at once (so quick
    // consecutive toggles build on each other) and rolls back on error.
    function setLabelMonitored(accountId, labelId, on, callback) {
        const ids = Labels.monitoredAfter(labelCatalogRaw, accountId, labelId, on);
        labelCatalogRaw = Labels.withMonitored(labelCatalogRaw, accountId, labelId, on);
        sendRequest("accounts.setMonitoredLabels", { "account": accountId, "labels": ids }, resp => {
            if (resp.error) {
                log.warn("accounts.setMonitoredLabels:", resp.error);
                refreshLabels(false);
            }
            if (callback)
                callback(resp);
        });
    }

    function snooze(ids, untilDate) {
        sendRequest("ops.snooze", {
            "ids": ids,
            "until": untilDate.toISOString()
        }, resp => {
            if (resp.error)
                log.warn("ops.snooze:", resp.error);
            refreshDebounce.restart();
        });
    }

    function unsnooze(ids) {
        _op("ops.unsnooze", ids);
    }

    function openAttachment(threadId, att, callback) {
        sendRequest("attachments.open", {
            "threadId": threadId,
            "messageId": (att && att.messageId) ? att.messageId : "",
            "attachmentId": (att && att.attachmentId) ? att.attachmentId : "",
            "filename": (att && att.filename) ? att.filename : "",
            "path": (att && att.path) ? att.path : ""
        }, resp => {
            if (callback)
                callback(resp);
        });
    }

    function openDraftAttachment(draft, att, callback) {
        sendRequest("attachments.open", {
            "draftId": (draft && draft.id) ? draft.id : "",
            "accountId": (draft && draft.accountId) ? draft.accountId : "",
            "messageId": (att && att.messageId) ? att.messageId : ((draft && draft.providerMessageId) ? draft.providerMessageId : ""),
            "attachmentId": (att && att.attachmentId) ? att.attachmentId : "",
            "filename": (att && att.filename) ? att.filename : "",
            "path": (att && att.path) ? att.path : ""
        }, resp => {
            if (callback)
                callback(resp);
        });
    }

    function saveAttachmentAs(threadId, att, destDir, callback) {
        sendRequest("attachments.saveAs", {
            "threadId": threadId,
            "messageId": (att && att.messageId) ? att.messageId : "",
            "attachmentId": (att && att.attachmentId) ? att.attachmentId : "",
            "filename": (att && att.filename) ? att.filename : "",
            "destDir": destDir || ""
        }, resp => {
            if (callback)
                callback(resp);
        });
    }

    function resyncAccount(accountId, callback) {
        const params = { "full": true };
        if (accountId && accountId !== "")
            params.account = accountId;
        sendRequest("system.sync", params, resp => {
            if (resp.error)
                log.warn("system.sync (full):", resp.error);
            resetArchiveHistory(true);
            refreshAccounts();
            refreshThreads();
            reloadCurrentThread();
            if (callback)
                callback(resp);
        });
    }

    function openWeb(id) {
        sendRequest("ui.openLink", {
            "id": id
        }, null);
    }

    // contactsNeedReauth: some account's token predates the contacts
    // scopes; Google suggestions need a re-consent (account reauth).
    property bool contactsNeedReauth: false

    // searchContacts feeds the compose autocomplete (ranked merge of
    // mail correspondents + Google contacts).
    function searchContacts(query, accountId, callback) {
        const params = {
            "query": query
        };
        if (accountId && accountId !== "")
            params.account = accountId;
        sendRequest("contacts.search", params, resp => {
            if (resp.error) {
                log.warn("contacts.search:", resp.error);
                callback([]);
                return;
            }
            contactsNeedReauth = !!resp.result.needsReauth;
            callback(resp.result.contacts || []);
        });
    }

    // compose sends a new message from the given account (with optional cc, bcc, attachments, draftId).
    function compose(accountId, to, subject, body, callback, extra) {
        const params = {
            "account": accountId,
            "to": to,
            "subject": subject,
            "body": body
        };
        if (extra) {
            if (extra.cc && extra.cc.length > 0)
                params.cc = extra.cc;
            if (extra.bcc && extra.bcc.length > 0)
                params.bcc = extra.bcc;
            if (extra.attachments && extra.attachments.length > 0)
                params.attachments = extra.attachments;
            if (extra.draftId && extra.draftId !== "")
                params.draftId = extra.draftId;
            if (extra.htmlBody && extra.htmlBody !== "")
                params.htmlBody = extra.htmlBody;
            if (extra.format && extra.format !== "")
                params.format = extra.format;
            if (extra.from && extra.from !== "")
                params.from = extra.from;
            if (extra.identityId && extra.identityId !== "")
                params.identityId = extra.identityId;
        }
        sendRequest("ops.compose", params, resp => {
            if (resp.error)
                log.warn("ops.compose:", resp.error);
            refreshDrafts(false);
            if (callback)
                callback(resp);
        });
    }

    // reply enqueues a reply on the thread (send_reply op:
    // optimistic, retried, mark-read hook applies). replyAll includes
    // the original To/Cc besides the sender.
    function reply(id, body, replyAll, callback, extra) {
        const params = {
            "id": id,
            "body": body,
            "replyAll": replyAll
        };
        if (extra) {
            if (extra.attachments && extra.attachments.length > 0)
                params.attachments = extra.attachments;
            if (extra.draftId && extra.draftId !== "")
                params.draftId = extra.draftId;
            if (extra.htmlBody && extra.htmlBody !== "")
                params.htmlBody = extra.htmlBody;
            if (extra.format && extra.format !== "")
                params.format = extra.format;
            if (extra.from && extra.from !== "")
                params.from = extra.from;
            if (extra.identityId && extra.identityId !== "")
                params.identityId = extra.identityId;
        }
        sendRequest("ops.reply", params, resp => {
            if (resp.error)
                log.warn("ops.reply:", resp.error);
            refreshDebounce.restart();
            refreshDrafts(false);
            if (callback)
                callback(resp);
        });
    }

    // forward sends the thread's latest message to new recipients as a
    // fresh compose ("Fwd:" subject + optional note + quoted original,
    // plain text). `to` is an array of addresses.
    function forward(id, to, note, callback) {
        sendRequest("ops.forward", {
            "id": id,
            "to": to,
            "body": note
        }, resp => {
            if (resp.error)
                log.warn("ops.forward:", resp.error);
            refreshDebounce.restart();
            if (callback)
                callback(resp);
        });
    }

    // searchRemoteHistory sweeps the FULL mailbox history server-side
    // (Gmail q= search) and ingests the results as cache backfill; the
    // refresh then surfaces them in the local search view.
    property bool remoteSearching: false

    function searchRemoteHistory(query) {
        if (remoteSearching)
            return;
        remoteSearching = true;
        const params = {
            "query": query
        };
        if (filterAccount !== "")
            params.account = filterAccount;
        sendRequest("threads.searchRemote", params, resp => {
            remoteSearching = false;
            if (resp.error)
                log.warn("threads.searchRemote:", resp.error);
            refreshThreads();
        });
    }

    // openWebSearch continues the query in the webmail (Gmail #search
    // deep link), scoped to the account filter when one is active.
    function openWebSearch(query) {
        const params = {
            "query": query
        };
        if (filterAccount !== "")
            params.account = filterAccount;
        sendRequest("ui.openSearch", params, resp => {
            if (resp.error)
                log.warn("ui.openSearch:", resp.error);
        });
    }

    function syncNow() {
        sendRequest("system.sync", {}, resp => {
            if (resp.error)
                log.warn("system.sync:", resp.error);
            resetArchiveHistory(true);
            refreshAccounts();
        });
    }

    function refreshDnd() {
        sendRequest("dnd.status", null, resp => {
            if (!resp.error && resp.result)
                dndEnabled = !!resp.result.enabled;
        });
    }

    function setDnd(enabled) {
        sendRequest(enabled ? "dnd.on" : "dnd.off", null, () => refreshDnd());
    }

    function quit() {
        sendRequest("system.exit", null, null);
        Qt.quit();
    }

    // ---- gmail account wizard -------------------------------------------

    function refreshGmailSetupSteps() {
        sendRequest("accounts.gmail.setupGuide", null, resp => {
            if (resp.error || !resp.result)
                return;
            gmailSetupSteps = resp.result.steps || [];
            gmailDefaultClientId = resp.result.defaultClientId || "";
            gmailHasDefaultCreds = !!resp.result.hasDefaultCreds;
        });
    }

    function refreshMicrosoftSetupSteps() {
        sendRequest("accounts.microsoft.setupGuide", null, resp => {
            if (!resp.error && resp.result) {
                microsoftSetupSteps = resp.result.steps || [];
                microsoftDefaultClientId = resp.result.defaultClientId || "";
                microsoftHasDefaultCreds = !!resp.result.hasDefaultCreds;
            }
        });
        sendRequest("accounts.imap.presets", null, resp => {
            if (!resp.error && resp.result)
                imapPresets = resp.result;
        });
        sendRequest("accounts.jmap.presets", null, resp => {
            if (!resp.error && resp.result)
                jmapPresets = resp.result;
        });
    }

    // params: {email, password, host, port, security, username, smtpHost,
    // smtpPort, webmailUrl}. The daemon tests the connection before
    // storing anything. callback({accountId, email}) or {error}.
    function addImapAccount(params, callback) {
        sendRequest("accounts.imap.add", params, resp => callback(resp.error ? resp : resp.result));
    }

    // params: {email, secret, sessionUrl, authMethod, username, webmailUrl}.
    // The daemon discovers /.well-known/jmap and tests authentication before
    // storing anything. callback({accountId, email}) or {error}.
    function addJmapAccount(params, callback) {
        sendRequest("accounts.jmap.add", params, resp => callback(resp.error ? resp : resp.result));
    }

    // params: {email, sessionUrl, clientId, clientSecret, webmailUrl}.
    // Discovers OAuth/OIDC metadata for the JMAP server and starts a PKCE
    // loopback consent flow. callback({state, authUrl}) or {error}.
    function startJmapOAuthFlow(params, callback) {
        sendRequest("accounts.jmap.oauthStart", params, resp => callback(resp.error ? resp : resp.result));
    }

    // params: {id, secret, username?, authMethod?}.
    // Validates and updates an existing JMAP account's password/token in place.
    function updateJmapCredentials(params, callback) {
        sendRequest("accounts.jmap.updateCredentials", params, resp => {
            if (!resp.error)
                refreshAccounts();
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    // params: {id, pushTransport?, initialMailboxLimit?, caCertPath?,
    // webmailUrl?, roleOverrides?}. Omitted keys keep their current value.
    function updateJmapConfig(params, callback) {
        sendRequest("accounts.jmap.updateConfig", params, resp => {
            if (!resp.error)
                refreshAccounts();
            if (callback)
                callback(resp.error ? resp : resp.result);
        });
    }

    // callback({state, authUrl}) or callback({error}). Pasting the whole
    // downloaded client_secret_*.json into the ID field also works: it
    // is detected and forwarded for the daemon to parse. Passing empty
    // arguments uses the daemon's resolved reusable OAuth client.
    function startGmailFlow(clientId, clientSecret, jsonPath, callback) {
        const params = _googleClientParams(clientId, clientSecret, jsonPath);
        sendRequest("accounts.gmail.start", params, resp => callback(resp.error ? resp : resp.result));
    }

    function startMicrosoftFlow(clientId, callback) {
        const params = {};
        if (clientId && clientId.trim() !== "")
            params.clientId = clientId.trim();
        sendRequest("accounts.microsoft.start", params, resp => callback(resp.error ? resp : resp.result));
    }

    // Long-running: resolves when the user finishes (or the daemon times
    // out after 5 minutes). callback({accountId, email}) or {error}.
    function completeGmailFlow(state, callback) {
        sendRequest("accounts.gmail.complete", {
            "state": state
        }, resp => {
            if (!resp.error) {
                refreshGmailSetupSteps();
                refreshMicrosoftSetupSteps();
            }
            callback(resp.error ? resp : resp.result);
        });
    }

    // Re-runs the OAuth consent for an existing Gmail account using the
    // client creds stored at add time (token expired or revoked). Opens
    // the browser and resolves via the same complete step as a fresh
    // add. callback(errorOrNull).
    function reauthAccount(accountId, callback) {
        sendRequest("accounts.reauth", {
            "id": accountId
        }, resp => {
            if (resp.error) {
                log.warn("accounts.reauth:", resp.error);
                if (callback)
                    callback(resp.error);
                return;
            }
            Qt.openUrlExternally(resp.result.authUrl);
            sendRequest("accounts.gmail.complete", {
                "state": resp.result.state
            }, done => {
                refreshAccounts();
                if (callback)
                    callback(done.error || null);
            });
        });
    }

    function cancelFlow(state) {
        sendRequest("accounts.flow.cancel", {
            "state": state
        }, null);
    }

    function removeAccount(accountId) {
        sendRequest("accounts.remove", {
            "id": accountId
        }, resp => {
            if (resp.error)
                log.warn("accounts.remove:", resp.error);
        });
    }
}
