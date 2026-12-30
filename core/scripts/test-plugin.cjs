const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const plugin = path.join(__dirname, '../../dms-plugin');
const source = fs.readFileSync(path.join(plugin, 'DankmailWidget.qml'), 'utf8');
function rig() {
    const root = {
        _statusReqId: 1,
        _threadsReqId: 2,
        _syncReqId: 3,
        threads: [{id: 9}],
        accounts: [{id: 'acc-1', email: 'ruben.garcia.sanchez@udg.mx'}],
        syncing: true,
        unread: 4,
        dnd: true,
        requestError: ''
    };
    const context = vm.createContext({
        root,
        syncGuard: {stop() {}},
        I18n: {trFor: (_id, text) => text === 'me' ? 'yo' : text}
    });
    for (const name of [
        'clearConnectionState',
        'unreadOf',
        'handleResponse',
        'accountEmailOf',
        'decodeBase64Utf8',
        'decodeMimeWords',
        'parseAddr',
        'displayAddrName',
        'isSelfAddr',
        'shortSenderName',
        'senderKey',
        'senderInfoOf',
        'senderOf'
    ]) {
        const fn = source.match(new RegExp('    function ' + name + '\\([^]*?\\n    }'));
        assert.ok(fn, name);
        root[name] = vm.runInContext('(' + fn[0].trim() + ')', context);
    }
    return root;
}
test('disconnect discards stale mail and request IDs before reconnecting', () => {
    const r = rig(); r.clearConnectionState();
    assert.equal(r.threads.length, 0); assert.equal(r.accounts.length, 0);
    assert.equal(r.unread, 0); assert.equal(r.dnd, false); assert.equal(r.syncing, false);
    r.handleResponse({id: 2, result: [{id: 10}]});
    assert.equal(r.threads.length, 0);
});
test('an IPC error preserves the list and explains the failure', () => {
    const r = rig(); r.handleResponse({id: 2, error: {message: 'private diagnostic'}});
    assert.equal(r.threads[0].id, 9); assert.ok(r.requestError.includes('request failed'));
    assert.ok(!r.requestError.includes('private diagnostic'));
    r.handleResponse({id: 3, error: {message: 'sync failed'}});
    assert.equal(r.syncing, false);
});
test('the badge includes unread mail filed into folders', () => {
    const r = rig();
    r.handleResponse({id: 1, result: {unread: 2, folderUnread: 3}}); assert.equal(r.unread, 5);
    r.handleResponse({id: 1, result: {unread: 2}}); assert.equal(r.unread, 2);
});
test('only the latest mailbox request may update the list', () => {
    const r = rig(); r._threadsReqId = 5;
    r.handleResponse({id: 2, result: [{id: 10}]}); assert.equal(r.threads[0].id, 9);
    r.handleResponse({id: 5, result: [{id: 11}]}); assert.equal(r.threads[0].id, 11);
    r.handleResponse({id: 5, result: 'bad payload'}); assert.equal(r.threads[0].id, 11);
});
test('each shipped plugin translation covers its QML strings', () => {
    const qml = fs.readdirSync(plugin).filter(f => f.endsWith('.qml')).map(f => fs.readFileSync(path.join(plugin, f), 'utf8')).join('\n');
    const terms = new Set([...qml.matchAll(/I18n\.trFor\("dankmailUnread", "([^"\n]*)"\)/g)].map(m => m[1]));
    for (const locale of fs.readdirSync(path.join(plugin, 'translations')).filter(f => f.endsWith('.json'))) {
        const table = JSON.parse(fs.readFileSync(path.join(plugin, 'translations', locale)));
        for (const term of terms) assert.equal(typeof table[term]?.[term], 'string', `${locale}: ${term}`);
        for (const term of Object.keys(table)) assert.ok(terms.has(term), `unused: ${term}`);
    }
});
test('the local installer carries plugin translations into a clean install', () => {
    const os = require('node:os');
    const {execFileSync} = require('node:child_process');
    const config = fs.mkdtempSync(path.join(os.tmpdir(), 'dankmail-plugin-install-'));
    try {
        execFileSync('make', ['install-dms-plugin', `USER_CONFIG_HOME=${config}`], {cwd: path.join(plugin, '..'), env: {...process.env, SUDO_USER: ''}});
        const installed = path.join(config, 'DankMaterialShell/plugins/dankmailUnread');
        for (const locale of fs.readdirSync(path.join(plugin, 'translations'))) {
            assert.equal(fs.readFileSync(path.join(installed, 'translations', locale), 'utf8'), fs.readFileSync(path.join(plugin, 'translations', locale), 'utf8'));
        }
    } finally {
        fs.rmSync(config, {recursive: true, force: true});
    }
});
test('plugin uses DCommon widgets and declares Dux Shell >=2.0.0 compatibility', () => {
    const manifest = JSON.parse(fs.readFileSync(path.join(plugin, 'plugin.json'), 'utf8'));
    assert.equal(manifest.requires_dms, '>=2.0.0');
    for (const file of fs.readdirSync(plugin).filter(f => f.endsWith('.qml'))) {
        const text = fs.readFileSync(path.join(plugin, file), 'utf8');
        if (file !== 'StartupCheck.qml') {
            assert.ok(text.includes('import qs.DCommon.Widgets'), `${file}: missing qs.DCommon.Widgets import`);
        }
        assert.ok(!text.includes('import qs.Widgets'), `${file}: deprecated qs.Widgets import`);
        assert.equal((text.match(/\bDank(?:ActionButton|Flickable|Icon|Button|Toggle|TextField|ListView|Dropdown|Slider|Tooltip)\b/g) || []).length, 0, `${file}: uses deprecated Dank* widget`);
    }
});
test('senderInfoOf formats threads, round-trips, multi-participants, and drafts', () => {
    const r = rig();
    const me = 'RUBEN JUAN SEBASTIAN GARCIA SANCHEZ <ruben.garcia.sanchez@udg.mx>';
    const martin = 'MARTIN PIZANO MORENO <martin.pizano@udg.mx>';
    const melanie = 'MELANIE REBECA ESTRADA SANCHEZ <melanie@alumnos.udg.mx>';

    const single = r.senderInfoOf({accountId: 'acc-1', participants: ['Notificaciones <n@banamex.com>'], messageCount: 1});
    assert.deepEqual(JSON.parse(JSON.stringify(single)), {prefix: '', latest: 'Notificaciones', count: 0});

    const reply = r.senderInfoOf({accountId: 'acc-1', participants: [me, martin], lastSender: martin, messageCount: 2});
    assert.deepEqual(JSON.parse(JSON.stringify(reply)), {prefix: 'yo, ', latest: 'MARTIN PIZANO MORENO', count: 2});
    assert.equal(r.senderOf({accountId: 'acc-1', participants: [me, martin], lastSender: martin, messageCount: 2}), 'yo, MARTIN PIZANO MORENO');

    const roundTrip = r.senderInfoOf({accountId: 'acc-1', participants: [melanie, me], lastSender: melanie, messageCount: 3});
    assert.deepEqual(JSON.parse(JSON.stringify(roundTrip)), {prefix: 'yo, ', latest: 'MELANIE REBECA ESTRADA SANCHEZ', count: 3});

    const many = r.senderInfoOf({
        accountId: 'acc-1',
        participants: [
            'Ernesto Antonio Zarco Ortiz <e@x.org>',
            'Lucas Ruppel <l@x.org>',
            'Macarena Francisca Williamson Modesto <m@x.org>'
        ],
        lastSender: 'Macarena Francisca Williamson Modesto <m@x.org>',
        messageCount: 11
    });
    assert.deepEqual(JSON.parse(JSON.stringify(many)), {prefix: 'Ernesto, …, ', latest: 'Macarena Francisca Williamson Modesto', count: 11});

    assert.deepEqual(JSON.parse(JSON.stringify(r.senderInfoOf({to: []}))), {prefix: '', latest: 'Draft', count: 0});
    assert.deepEqual(JSON.parse(JSON.stringify(r.senderInfoOf({to: ['Ada Lovelace <ada@x.org>']}))), {prefix: '', latest: 'Ada Lovelace', count: 0});
});
