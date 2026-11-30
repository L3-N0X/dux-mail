.pragma library

// Provider cursors belong to one account scope and one connection. A late
// response may fill the cache, but must not replace the current UI state.
function create(request, state, refreshed, options) {
    var opts = options || {};
    var ttlMs = opts.ttlMs || 0;
    var now = opts.now || function() { return Date.now(); };
    var generation = 0, account = "", active = false, currentView = "";
    var next = null, loading = false, warning = "", unsupported = false;
    var cache = {};

    function cacheKey(viewKey, scope) {
        return (viewKey || "") + "|" + (scope || "");
    }
    function copyNext(obj) {
        return obj ? Object.assign({}, obj) : {};
    }
    function publish() {
        state(loading, active && (next === null || Object.keys(next).length > 0), warning, unsupported);
    }
    function load() {
        if (!active || loading || (next !== null && Object.keys(next).length === 0))
            return;
        loading = true;
        warning = "";
        publish();
        var current = generation, view = currentView, acct = account, params = {};
        if (account !== "") params.account = account;
        if (next !== null) params.next = next;
        request(params, function(response) {
            if (current !== generation) return;
            loading = false;
            if (response.error) {
                warning = response.error;
            } else {
                var result = response.result || {};
                next = result.next || {};
                warning = result.warning || "";
                unsupported = !result.supported && Object.keys(next).length === 0;
                if (ttlMs > 0 && warning === "" && !unsupported && result.supported > 0) {
                    cache[cacheKey(view, acct)] = {
                        next: copyNext(next),
                        loadedAt: now()
                    };
                }
                refreshed();
            }
            publish();
        });
    }
    return {
        reset: function(scope, enabled, viewKey, force) {
            generation++;
            account = scope || "";
            active = !!enabled;
            currentView = viewKey || "";
            loading = false;
            warning = "";
            unsupported = false;
            var key = cacheKey(currentView, account);
            if (force)
                delete cache[key];
            if (active && ttlMs > 0 && !force) {
                var entry = cache[key];
                if (entry && (now() - entry.loadedAt) < ttlMs) {
                    next = copyNext(entry.next);
                    publish();
                    return;
                }
            }
            next = null;
            publish();
            if (active) load();
        },
        load: load
    };
}
