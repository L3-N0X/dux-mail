import QtQuick
import QtQuick.Layouts
import Quickshell
import qs.Common
import qs.Services
import qs.Widgets

// Settings: notification buttons, snooze default, chained-action
// policies, and account management. Everything applies live through
// the daemon (settings.set) — no restarts.
FloatingWindow {
    id: modal

    title: I18n.tr("Settings", "settings title")
    implicitWidth: 640
    implicitHeight: 660
    minimumSize: Qt.size(540, 480)
    color: Theme.surface
    visible: false

    signal addAccountRequested

    onVisibleChanged: {
        if (!visible)
            mcpPage.cancelPendingAuth();
    }

    property int currentTab: 0
    property bool settingDefaultMail: false
    property string defaultMailError: ""
    readonly property var s: DankMailService.settingsData

    function show() {
        currentTab = 0;
        defaultMailError = "";
        DankMailService.refreshSettings();
        DankMailService.refreshAccounts();
        DankMailService.refreshStatus();
        DankMailService.refreshMCPStatus();
        DankMailService.refreshDefaultMailStatus();
        visible = true;
    }

    function showMCP() {
        currentTab = 1;
        DankMailService.refreshMCPStatus();
        DankMailService.refreshAccounts();
        visible = true;
    }

    function showAbout() {
        currentTab = 2;
        DankMailService.refreshStatus();
        DankMailService.refreshAccounts();
        visible = true;
    }

    Shortcut {
        sequence: "Escape"
        onActivated: modal.visible = false
    }

    function actionEnabled(key) {
        const list = (s && s.notifyActions) ? s.notifyActions : [];
        return list.indexOf(key) !== -1;
    }

    function toggleAction(key) {
        let list = ((s && s.notifyActions) ? s.notifyActions : []).slice();
        const i = list.indexOf(key);
        if (i !== -1)
            list.splice(i, 1);
        else
            list.push(key);
        DankMailService.updateSettings({
            "notifyActions": list
        }, null);
    }

    ColumnLayout {
        anchors.fill: parent
        anchors.margins: Theme.spacingXL
        spacing: Theme.spacingL

        RowLayout {
            Layout.fillWidth: true
            spacing: Theme.spacingM

            DankIcon {
                name: "settings"
                size: Theme.iconSize
                color: Theme.primary
            }

            StyledText {
                Layout.fillWidth: true
                text: I18n.tr("Settings", "settings title")
                font.pixelSize: Theme.fontSizeLarge
                font.weight: Font.DemiBold
            }

            DankActionButton {
                iconName: "close"
                onClicked: modal.visible = false
            }
        }

        RowLayout {
            Layout.fillWidth: true
            spacing: Theme.spacingS

            Repeater {
                model: [
                    {
                        "index": 0,
                        "icon": "tune",
                        "label": I18n.tr("General", "settings tab")
                    },
                    {
                        "index": 1,
                        "icon": "smart_toy",
                        "label": I18n.tr("AI / MCP", "settings tab")
                    },
                    {
                        "index": 2,
                        "icon": "info",
                        "label": I18n.tr("About", "settings tab")
                    }
                ]

                delegate: StyledRect {
                    id: tabChip
                    required property var modelData
                    readonly property bool active: modal.currentTab === modelData.index

                    width: tabRow.implicitWidth + Theme.spacingL * 2
                    height: 34
                    radius: 17
                    color: active ? Theme.primaryContainer : Theme.surfaceContainerHigh

                    Row {
                        id: tabRow
                        anchors.centerIn: parent
                        spacing: Theme.spacingXS

                        DankIcon {
                            name: tabChip.modelData.icon
                            size: Theme.iconSizeSmall
                            color: tabChip.active ? Theme.onPrimaryContainer : Theme.surfaceTextMedium
                            anchors.verticalCenter: parent.verticalCenter
                        }

                        StyledText {
                            text: tabChip.modelData.label
                            font.pixelSize: Theme.fontSizeSmall
                            font.weight: tabChip.active ? Font.DemiBold : Font.Normal
                            color: tabChip.active ? Theme.onPrimaryContainer : Theme.surfaceTextMedium
                            anchors.verticalCenter: parent.verticalCenter
                        }
                    }

                    StateLayer {
                        stateColor: Theme.primary
                        cornerRadius: 17
                        onClicked: {
                            modal.currentTab = tabChip.modelData.index;
                            if (modal.currentTab === 1)
                                DankMailService.refreshMCPStatus();
                            else if (modal.currentTab === 2)
                                DankMailService.refreshStatus();
                        }
                    }
                }
            }

            Item {
                Layout.fillWidth: true
            }
        }

        Rectangle {
            Layout.fillWidth: true
            Layout.preferredHeight: 1
            color: Theme.outlineMedium
        }

        DankFlickable {
            Layout.fillWidth: true
            Layout.fillHeight: true
            visible: modal.currentTab === 0
            contentHeight: settingsColumn.implicitHeight
            clip: true

            ColumnLayout {
                id: settingsColumn
                width: parent.width
                spacing: Theme.spacingL

                // ---- notifications ------------------------------------
                StyledText {
                    text: I18n.tr("Notification buttons", "settings section")
                    font.pixelSize: Theme.fontSizeMedium
                    font.weight: Font.DemiBold
                    color: Theme.primary
                }

                StyledText {
                    Layout.fillWidth: true
                    text: I18n.tr("Pick the inline actions on new-mail notifications. Most notification servers show at most 3 buttons.", "settings")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceTextMedium
                    wrapMode: Text.WordWrap
                }

                Flow {
                    Layout.fillWidth: true
                    spacing: Theme.spacingS

                    // Same order as the per-thread action bar in the app.
                    Repeater {
                        model: [
                            {
                                "key": "archive",
                                "label": I18n.tr("Archive", "notify action")
                            },
                            {
                                "key": "trash",
                                "label": I18n.tr("Trash", "notify action")
                            },
                            {
                                "key": "read",
                                "label": I18n.tr("Mark read", "notify action")
                            },
                            {
                                "key": "snooze",
                                "label": I18n.tr("Snooze", "notify action")
                            },
                            {
                                "key": "open",
                                "label": I18n.tr("Open in web", "notify action")
                            }
                        ]

                        delegate: StyledRect {
                            id: actionChip
                            required property var modelData
                            readonly property bool active: modal.actionEnabled(modelData.key)

                            width: chipLabel.implicitWidth + Theme.spacingXL
                            height: 32
                            radius: 16
                            color: active ? Theme.primaryContainer : Theme.surfaceContainerHigh

                            StyledText {
                                id: chipLabel
                                anchors.centerIn: parent
                                text: actionChip.modelData.label
                                font.pixelSize: Theme.fontSizeSmall
                                color: actionChip.active ? Theme.onPrimaryContainer : Theme.surfaceTextMedium
                            }

                            StateLayer {
                                stateColor: Theme.primary
                                onClicked: modal.toggleAction(actionChip.modelData.key)
                            }
                        }
                    }
                }

                StyledText {
                    Layout.fillWidth: true
                    text: I18n.tr("What the notification's snooze button does:", "settings")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceTextMedium
                }

                Flow {
                    Layout.fillWidth: true
                    spacing: Theme.spacingS

                    Repeater {
                        model: [
                            {
                                "key": "hour",
                                "label": I18n.tr("In 1 hour", "snooze")
                            },
                            {
                                "key": "evening",
                                "label": I18n.tr("This evening", "snooze")
                            },
                            {
                                "key": "tomorrow",
                                "label": I18n.tr("Tomorrow", "snooze")
                            },
                            {
                                "key": "laterweek",
                                "label": I18n.tr("Later this week", "snooze")
                            },
                            {
                                "key": "weekend",
                                "label": I18n.tr("This weekend", "snooze")
                            },
                            {
                                "key": "nextweek",
                                "label": I18n.tr("Next week", "snooze")
                            },
                            {
                                "key": "minutes",
                                "label": I18n.tr("Fixed minutes", "snooze")
                            }
                        ]

                        delegate: StyledRect {
                            id: presetChip
                            required property var modelData
                            readonly property bool active: modal.s && modal.s.snoozePreset === modelData.key

                            width: presetChipLabel.implicitWidth + Theme.spacingL
                            height: 30
                            radius: 15
                            color: active ? Theme.primaryContainer : Theme.surfaceContainerHigh

                            StyledText {
                                id: presetChipLabel
                                anchors.centerIn: parent
                                text: presetChip.modelData.label
                                font.pixelSize: Theme.fontSizeSmall
                                color: presetChip.active ? Theme.onPrimaryContainer : Theme.surfaceTextMedium
                            }

                            StateLayer {
                                stateColor: Theme.primary
                                onClicked: DankMailService.updateSettings({
                                    "snoozePreset": presetChip.modelData.key
                                }, null)
                            }
                        }
                    }
                }

                RowLayout {
                    Layout.fillWidth: true
                    spacing: Theme.spacingM
                    visible: modal.s && modal.s.snoozePreset === "minutes"

                    StyledText {
                        text: I18n.tr("Notification snooze duration (minutes)", "settings")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                    }

                    DankTextField {
                        Layout.preferredWidth: 100
                        text: (modal.s && modal.s.snoozeMinutes) ? String(modal.s.snoozeMinutes) : "60"
                        onAccepted: {
                            const mins = parseInt(text);
                            if (mins > 0)
                                DankMailService.updateSettings({
                                    "snoozeMinutes": mins
                                }, null);
                        }
                    }
                }

                Rectangle {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 1
                    color: Theme.outlineLight
                }

                // ---- chained actions ----------------------------------
                StyledText {
                    text: I18n.tr("Chained actions", "settings section")
                    font.pixelSize: Theme.fontSizeMedium
                    font.weight: Font.DemiBold
                    color: Theme.primary
                }

                Repeater {
                    model: [
                        {
                            "key": "markReadOnPreview",
                            "label": I18n.tr("Opening the preview marks the thread read", "settings")
                        },
                        {
                            "key": "markReadOnReply",
                            "label": I18n.tr("Sending a reply marks the thread read", "settings")
                        },
                        {
                            "key": "markReadOnTrash",
                            "label": I18n.tr("Trashing also marks read", "settings")
                        },
                        {
                            "key": "unarchiveOnStar",
                            "label": I18n.tr("Starring moves the thread back to the inbox", "settings")
                        }
                    ]

                    delegate: RowLayout {
                        id: policyRow
                        required property var modelData
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        StyledText {
                            Layout.fillWidth: true
                            text: policyRow.modelData.label
                            font.pixelSize: Theme.fontSizeSmall
                            wrapMode: Text.WordWrap
                        }

                        DankToggle {
                            checked: modal.s ? !!modal.s[policyRow.modelData.key] : false
                            onToggled: checked => {
                                const patch = {};
                                patch[policyRow.modelData.key] = checked;
                                DankMailService.updateSettings(patch, null);
                            }
                        }
                    }
                }

                Rectangle {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 1
                    color: Theme.outlineLight
                }

                // ---- sync interval ------------------------------------
                StyledText {
                    text: I18n.tr("Sync interval", "settings section")
                    font.pixelSize: Theme.fontSizeMedium
                    font.weight: Font.DemiBold
                    color: Theme.primary
                }

                StyledText {
                    Layout.fillWidth: true
                    text: I18n.tr("How often each account is polled for new mail. Shorter is snappier; all options stay well within provider rate limits.", "settings")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceTextMedium
                    wrapMode: Text.WordWrap
                }

                Flow {
                    Layout.fillWidth: true
                    spacing: Theme.spacingS

                    Repeater {
                        model: [
                            {
                                "value": 30,
                                "label": I18n.tr("30 seconds", "sync interval")
                            },
                            {
                                "value": 60,
                                "label": I18n.tr("1 minute", "sync interval")
                            },
                            {
                                "value": 120,
                                "label": I18n.tr("2 minutes", "sync interval")
                            },
                            {
                                "value": 300,
                                "label": I18n.tr("5 minutes", "sync interval")
                            },
                            {
                                "value": 900,
                                "label": I18n.tr("15 minutes", "sync interval")
                            }
                        ]

                        delegate: StyledRect {
                            id: intervalChip
                            required property var modelData
                            readonly property bool active: (modal.s ? (modal.s.pollSeconds || 60) : 60) === modelData.value

                            width: intervalChipLabel.implicitWidth + Theme.spacingL
                            height: 30
                            radius: 15
                            color: active ? Theme.primaryContainer : Theme.surfaceContainerHigh

                            StyledText {
                                id: intervalChipLabel
                                anchors.centerIn: parent
                                text: intervalChip.modelData.label
                                font.pixelSize: Theme.fontSizeSmall
                                color: intervalChip.active ? Theme.onPrimaryContainer : Theme.surfaceTextMedium
                            }

                            StateLayer {
                                stateColor: Theme.primary
                                onClicked: DankMailService.updateSettings({
                                    "pollSeconds": intervalChip.modelData.value
                                }, null)
                            }
                        }
                    }
                }

                Rectangle {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 1
                    color: Theme.outlineLight
                }

                // ---- default mail app ---------------------------------
                ColumnLayout {
                    id: defaultMailCol
                    Layout.fillWidth: true
                    spacing: Theme.spacingXS

                    readonly property var dm: DankMailService.defaultMailStatus
                    readonly property bool isDefaultMail: !!(dm && dm.isDefault)
                    readonly property string currentDefaultId: (dm && dm.desktopId) ? String(dm.desktopId).replace(/\.desktop$/, "") : ""

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Default mail app", "settings section")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.primary
                        }

                        Rectangle {
                            visible: defaultMailCol.isDefaultMail
                            width: defaultBadgeText.implicitWidth + Theme.spacingM
                            height: 24
                            radius: 12
                            color: Theme.withAlpha(Theme.success, 0.16)

                            StyledText {
                                id: defaultBadgeText
                                anchors.centerIn: parent
                                text: I18n.tr("Default", "settings section")
                                font.pixelSize: Theme.fontSizeSmall
                                font.weight: Font.Medium
                                color: Theme.success
                            }
                        }

                        DankButton {
                            visible: !defaultMailCol.isDefaultMail
                            enabled: !modal.settingDefaultMail
                            busy: modal.settingDefaultMail
                            text: I18n.tr("Set as default", "settings section")
                            iconName: "mark_email_read"
                            buttonHeight: 28
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.primary, 0.14)
                            textColor: Theme.primary
                            onClicked: {
                                modal.defaultMailError = "";
                                modal.settingDefaultMail = true;
                                DankMailService.setDefaultMailApp(resp => {
                                    modal.settingDefaultMail = false;
                                    if (resp && resp.error)
                                        modal.defaultMailError = resp.error;
                                });
                            }
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                        text: defaultMailCol.isDefaultMail
                            ? I18n.tr("Dux Mail is your default app for mailto: links.", "settings section")
                            : defaultMailCol.currentDefaultId !== ""
                                ? I18n.tr("Currently set to %1. Set Dux Mail as default to open mailto: links directly in the composer.", "settings section").arg(defaultMailCol.currentDefaultId)
                                : I18n.tr("Not set yet. Set Dux Mail as default to open mailto: links directly in the composer.", "settings section")
                    }

                    StyledText {
                        visible: modal.defaultMailError !== ""
                        Layout.fillWidth: true
                        text: modal.defaultMailError
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.error
                        wrapMode: Text.WordWrap
                    }
                }

                Rectangle {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 1
                    color: Theme.outlineLight
                }

                // ---- accounts -----------------------------------------
                RowLayout {
                    Layout.fillWidth: true
                    spacing: Theme.spacingS

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Accounts", "settings section")
                        font.pixelSize: Theme.fontSizeMedium
                        font.weight: Font.DemiBold
                        color: Theme.primary
                    }

                    DankButton {
                        text: I18n.tr("AI / MCP (Client 2)", "settings section")
                        iconName: "smart_toy"
                        buttonHeight: 28
                        horizontalPadding: Theme.spacingM
                        backgroundColor: Theme.withAlpha(Theme.primary, 0.14)
                        textColor: Theme.primary
                        onClicked: {
                            modal.currentTab = 1;
                            DankMailService.refreshMCPStatus();
                        }
                    }

                    DankActionButton {
                        iconName: "person_add"
                        onClicked: {
                            modal.visible = false;
                            modal.addAccountRequested();
                        }
                    }
                }

                StyledText {
                    Layout.fillWidth: true
                    text: I18n.tr("Desktop mail accounts (Gmail uses Client 1 OAuth). If you also connect AI agents (dmail mcp) to Gmail, configure the separate Client 2 afterwards in the AI / MCP tab.", "settings section")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceTextMedium
                    wrapMode: Text.WordWrap
                }

                Repeater {
                    model: DankMailService.accounts

                    delegate: StyledRect {
                        id: acctRow
                        required property var modelData
                        property bool reauthPending: false
                        property bool resyncPending: false
                        property bool editingJmapCreds: false
                        property bool updatingJmapCreds: false
                        property string jmapNewSecret: ""
                        property string jmapNewUsername: ""
                        property string jmapCredError: ""
                        property bool editingJmapSettings: false
                        property bool savingJmapSettings: false
                        property string jmapSettingsError: ""
                        property string jmapPush: ""
                        property string jmapSyncLimit: ""
                        property string jmapCaCert: ""
                        property string jmapWebmail: ""
                        property var jmapRoles: ({})
                        readonly property var jmapRoleKeys: ["inbox", "archive", "trash", "junk", "sent", "drafts"]
                        readonly property bool isJmapSecretAccount: modelData.type === "jmap" && modelData.authMethod !== "oauth"

                        function loadJmapSettings() {
                            const j = modelData.jmap || {};
                            jmapPush = j.pushTransport || "";
                            jmapSyncLimit = j.initialMailboxLimit > 0 ? String(j.initialMailboxLimit) : "";
                            jmapCaCert = j.caCertPath || "";
                            jmapWebmail = j.webmailUrl || "";
                            const roles = {};
                            const src = j.roleOverrides || {};
                            for (let i = 0; i < jmapRoleKeys.length; i++)
                                roles[jmapRoleKeys[i]] = src[jmapRoleKeys[i]] || "";
                            jmapRoles = roles;
                            jmapSettingsError = "";
                        }

                        function jmapRolePlaceholder(role) {
                            switch (role) {
                            case "inbox":
                                return I18n.tr("Inbox mailbox ID", "settings");
                            case "archive":
                                return I18n.tr("Archive mailbox ID", "settings");
                            case "trash":
                                return I18n.tr("Trash mailbox ID", "settings");
                            case "junk":
                                return I18n.tr("Junk mailbox ID", "settings");
                            case "sent":
                                return I18n.tr("Sent mailbox ID", "settings");
                            default:
                                return I18n.tr("Drafts mailbox ID", "settings");
                            }
                        }

                        function saveJmapSettings() {
                            const limit = parseInt(jmapSyncLimit.trim());
                            const roles = {};
                            for (let i = 0; i < jmapRoleKeys.length; i++)
                                roles[jmapRoleKeys[i]] = String(jmapRoles[jmapRoleKeys[i]] || "").trim();
                            jmapSettingsError = "";
                            savingJmapSettings = true;
                            DankMailService.updateJmapConfig({
                                "id": modelData.id,
                                "pushTransport": jmapPush,
                                "initialMailboxLimit": isNaN(limit) || limit < 0 ? 0 : limit,
                                "caCertPath": jmapCaCert.trim(),
                                "webmailUrl": jmapWebmail.trim(),
                                "roleOverrides": roles
                            }, res => {
                                acctRow.savingJmapSettings = false;
                                if (res && res.error) {
                                    acctRow.jmapSettingsError = res.error;
                                    return;
                                }
                                acctRow.editingJmapSettings = false;
                            });
                        }
                        Layout.fillWidth: true
                        implicitHeight: accountOuterCol.implicitHeight + Theme.spacingM * 2
                        color: Theme.surfaceContainer

                        ColumnLayout {
                            id: accountOuterCol
                            anchors.fill: parent
                            anchors.margins: Theme.spacingM
                            spacing: Theme.spacingS

                            RowLayout {
                                id: accountContent
                                Layout.fillWidth: true
                                spacing: Theme.spacingM

                                Rectangle {
                                    width: 10
                                    height: 10
                                    radius: 5
                                    color: DankMailService.accountColor(acctRow.modelData.id)
                                }

                                ColumnLayout {
                                    Layout.fillWidth: true
                                    spacing: 0

                                    StyledText {
                                        Layout.fillWidth: true
                                        text: acctRow.modelData.email
                                        elide: Text.ElideMiddle
                                        font.pixelSize: Theme.fontSizeSmall
                                        font.weight: Font.DemiBold
                                    }

                                    StyledText {
                                        Layout.fillWidth: true
                                        wrapMode: Text.WordWrap
                                        text: (acctRow.modelData.type === "gmail" ? I18n.tr("Google (Client 1)", "account status") : acctRow.modelData.type === "microsoft" ? "Microsoft" : acctRow.modelData.type === "jmap" ? "JMAP" : "IMAP") + " · " + (acctRow.modelData.needsReauth ? I18n.tr("Sign in required", "account status") : acctRow.modelData.lastError ? I18n.tr("Sync paused", "account status") : I18n.tr("Connected", "account status")) + (acctRow.modelData.unread > 0 ? " · " + acctRow.modelData.unread + " " + I18n.tr("unread", "tray tooltip") : "")
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: acctRow.modelData.status === "active" ? Theme.surfaceTextMedium : Theme.warning
                                    }
                                    StyledText {
                                        Layout.fillWidth: true
                                        visible: !!acctRow.modelData.lastSyncAt
                                        text: I18n.tr("Last completed sync: %1", "account status").arg(acctRow.modelData.lastSyncAt ? Qt.formatDateTime(new Date(acctRow.modelData.lastSyncAt), "d MMM HH:mm") : "")
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.surfaceTextMedium
                                        wrapMode: Text.WordWrap
                                    }

                                    StyledText {
                                        Layout.fillWidth: true
                                        visible: !!acctRow.modelData.lastError
                                        text: acctRow.modelData.syncNotice || acctRow.modelData.authError || acctRow.modelData.lastError || ""
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.warning
                                        wrapMode: Text.WrapAnywhere
                                    }
                                }

                                // Full resync: re-fetches message bodies and attachments metadata.
                                DankActionButton {
                                    enabled: !acctRow.resyncPending
                                    iconName: acctRow.resyncPending ? "hourglass_top" : "sync"
                                    iconColor: acctRow.resyncPending ? Theme.primary : Theme.surfaceTextMedium
                                    onClicked: {
                                        acctRow.resyncPending = true;
                                        DankMailService.resyncAccount(acctRow.modelData.id, () => {
                                            acctRow.resyncPending = false;
                                        });
                                    }
                                }

                                // Re-run OAuth consent (Gmail, Microsoft, JMAP OAuth) or toggle
                                // in-place password/token update for Basic/Bearer JMAP accounts.
                                DankActionButton {
                                    visible: acctRow.modelData.type === "gmail" || acctRow.modelData.type === "microsoft" || acctRow.modelData.type === "jmap" || acctRow.modelData.needsReauth
                                    enabled: !acctRow.reauthPending
                                    iconName: acctRow.reauthPending ? "hourglass_top" : "key"
                                    iconColor: (acctRow.modelData.status === "auth_error" || acctRow.modelData.needsReauth) ? Theme.warning : (acctRow.editingJmapCreds ? Theme.primary : Theme.surfaceTextMedium)
                                    onClicked: {
                                        if (acctRow.isJmapSecretAccount) {
                                            acctRow.editingJmapCreds = !acctRow.editingJmapCreds;
                                            acctRow.jmapCredError = "";
                                            if (!acctRow.editingJmapCreds) {
                                                acctRow.jmapNewSecret = "";
                                                acctRow.jmapNewUsername = "";
                                            }
                                            return;
                                        }
                                        acctRow.reauthPending = true;
                                        DankMailService.reauthAccount(acctRow.modelData.id, err => {
                                            acctRow.reauthPending = false;
                                        });
                                    }
                                }

                                // JMAP connection settings (push transport, sync
                                // limit, custom CA, webmail, mailbox overrides).
                                DankActionButton {
                                    visible: acctRow.modelData.type === "jmap"
                                    iconName: "tune"
                                    iconColor: acctRow.editingJmapSettings ? Theme.primary : Theme.surfaceTextMedium
                                    onClicked: {
                                        if (!acctRow.editingJmapSettings)
                                            acctRow.loadJmapSettings();
                                        acctRow.editingJmapSettings = !acctRow.editingJmapSettings;
                                    }
                                }

                                DankActionButton {
                                    iconName: "delete"
                                    iconColor: Theme.error
                                    onClicked: DankMailService.removeAccount(acctRow.modelData.id)
                                }
                            }

                            // In-place JMAP password/token updater.
                            ColumnLayout {
                                visible: acctRow.editingJmapCreds
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                DankTextField {
                                    visible: acctRow.modelData.authMethod !== "bearer"
                                    Layout.fillWidth: true
                                    placeholderText: I18n.tr("Username (optional, leave empty to keep)", "settings")
                                    text: acctRow.jmapNewUsername
                                    onTextChanged: acctRow.jmapNewUsername = text
                                }

                                RowLayout {
                                    Layout.fillWidth: true
                                    spacing: Theme.spacingS

                                    DankTextField {
                                        Layout.fillWidth: true
                                        placeholderText: acctRow.modelData.authMethod === "bearer"
                                            ? I18n.tr("New API or bearer token", "settings")
                                            : I18n.tr("New password (or app password)", "settings")
                                        text: acctRow.jmapNewSecret
                                        echoMode: TextInput.Password
                                        onTextChanged: acctRow.jmapNewSecret = text
                                    }

                                    DankButton {
                                        enabled: acctRow.jmapNewSecret !== "" && !acctRow.updatingJmapCreds
                                        busy: acctRow.updatingJmapCreds
                                        text: I18n.tr("Update", "settings")
                                        buttonHeight: 34
                                        horizontalPadding: Theme.spacingM
                                        backgroundColor: Theme.primary
                                        textColor: Theme.primaryText
                                        onClicked: {
                                            acctRow.jmapCredError = "";
                                            acctRow.updatingJmapCreds = true;
                                            DankMailService.updateJmapCredentials({
                                                "id": acctRow.modelData.id,
                                                "secret": acctRow.jmapNewSecret,
                                                "username": acctRow.jmapNewUsername.trim()
                                            }, res => {
                                                acctRow.updatingJmapCreds = false;
                                                if (res && res.error) {
                                                    acctRow.jmapCredError = res.error;
                                                    return;
                                                }
                                                acctRow.jmapNewSecret = "";
                                                acctRow.jmapNewUsername = "";
                                                acctRow.editingJmapCreds = false;
                                            });
                                        }
                                    }
                                }

                                StyledText {
                                    visible: acctRow.jmapCredError !== ""
                                    Layout.fillWidth: true
                                    text: acctRow.jmapCredError
                                    font.pixelSize: Theme.fontSizeSmall
                                    color: Theme.error
                                    wrapMode: Text.WordWrap
                                }
                            }

                            // In-place JMAP connection settings editor.
                            ColumnLayout {
                                visible: acctRow.editingJmapSettings
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                RowLayout {
                                    Layout.fillWidth: true
                                    spacing: Theme.spacingS

                                    StyledText {
                                        Layout.fillWidth: true
                                        text: I18n.tr("Push transport", "settings")
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.surfaceTextMedium
                                    }

                                    StyledRect {
                                        Layout.preferredWidth: jmapPushLabel.implicitWidth + Theme.spacingL
                                        Layout.preferredHeight: 34
                                        radius: Theme.cornerRadiusSmall
                                        color: Theme.surfaceContainerHigh

                                        StyledText {
                                            id: jmapPushLabel
                                            anchors.centerIn: parent
                                            text: acctRow.jmapPush === "eventsource" ? "EventSource" : acctRow.jmapPush === "websocket" ? "WebSocket" : I18n.tr("Automatic", "settings")
                                            font.pixelSize: Theme.fontSizeSmall
                                        }

                                        StateLayer {
                                            stateColor: Theme.primary
                                            onClicked: acctRow.jmapPush = acctRow.jmapPush === "" ? "eventsource" : (acctRow.jmapPush === "eventsource" ? "websocket" : "")
                                        }
                                    }
                                }

                                DankTextField {
                                    Layout.fillWidth: true
                                    placeholderText: I18n.tr("Initial sync limit per mailbox (default 200)", "settings")
                                    text: acctRow.jmapSyncLimit
                                    onTextChanged: acctRow.jmapSyncLimit = text
                                }

                                DankTextField {
                                    Layout.fillWidth: true
                                    placeholderText: I18n.tr("Custom CA certificate PEM path (optional, LAN TLS)", "account wizard")
                                    text: acctRow.jmapCaCert
                                    onTextChanged: acctRow.jmapCaCert = text
                                }

                                DankTextField {
                                    Layout.fillWidth: true
                                    placeholderText: I18n.tr("Webmail URL (optional)", "account wizard")
                                    text: acctRow.jmapWebmail
                                    onTextChanged: acctRow.jmapWebmail = text
                                }

                                StyledText {
                                    Layout.fillWidth: true
                                    text: I18n.tr("Mailbox overrides: leave a field empty to detect the mailbox by its server role.", "settings")
                                    font.pixelSize: Theme.fontSizeSmall
                                    color: Theme.surfaceTextMedium
                                    wrapMode: Text.WordWrap
                                }

                                GridLayout {
                                    Layout.fillWidth: true
                                    columns: 2
                                    columnSpacing: Theme.spacingS
                                    rowSpacing: Theme.spacingS

                                    Repeater {
                                        model: acctRow.jmapRoleKeys

                                        DankTextField {
                                            required property string modelData
                                            Layout.fillWidth: true
                                            placeholderText: acctRow.jmapRolePlaceholder(modelData)
                                            text: acctRow.jmapRoles[modelData] || ""
                                            onTextChanged: {
                                                if ((acctRow.jmapRoles[modelData] || "") === text)
                                                    return;
                                                const next = Object.assign({}, acctRow.jmapRoles);
                                                next[modelData] = text;
                                                acctRow.jmapRoles = next;
                                            }
                                        }
                                    }
                                }

                                RowLayout {
                                    Layout.fillWidth: true
                                    spacing: Theme.spacingS

                                    StyledText {
                                        Layout.fillWidth: true
                                        visible: acctRow.jmapSettingsError !== ""
                                        text: acctRow.jmapSettingsError
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.error
                                        wrapMode: Text.WordWrap
                                    }

                                    Item {
                                        Layout.fillWidth: true
                                        visible: acctRow.jmapSettingsError === ""
                                    }

                                    DankButton {
                                        enabled: !acctRow.savingJmapSettings
                                        busy: acctRow.savingJmapSettings
                                        text: I18n.tr("Save", "label settings")
                                        buttonHeight: 34
                                        horizontalPadding: Theme.spacingM
                                        backgroundColor: Theme.primary
                                        textColor: Theme.primaryText
                                        onClicked: acctRow.saveJmapSettings()
                                    }
                                }
                            }
                        }
                    }
                }

                Rectangle {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 1
                    color: Theme.outlineLight
                    visible: DankMailService.labelsAvailable
                }

                // ---- labels -------------------------------------------
                LabelSettings {
                    Layout.fillWidth: true
                }
            }
        }

        SettingsMCPPage {
            id: mcpPage
            Layout.fillWidth: true
            Layout.fillHeight: true
            visible: modal.currentTab === 1
        }

        SettingsAboutPage {
            Layout.fillWidth: true
            Layout.fillHeight: true
            visible: modal.currentTab === 2
        }
    }
}
