import QtQuick
import QtQuick.Layouts
import qs.Common
import qs.Modals
import qs.Services
import qs.Widgets

// AI / MCP setup & live status inside SettingsModal: shows Client 2 and
// per-account gmailmcp readiness alongside direct in-app Client 2 setup,
// browser authorization, connectivity test, and Client 1 vs Client 2 guidance.
Item {
    id: mcpPage

    readonly property string gmailMcpApiUrl: "https://console.cloud.google.com/apis/library/gmailmcp.googleapis.com"
    readonly property string clientsUrl: "https://console.cloud.google.com/auth/clients"
    readonly property string mcpDocsUrl: "https://github.com/arqueon/dux-mail/blob/main/docs/gmail-mcp-setup.md"

    readonly property var st: DankMailService.mcpStatus
    readonly property bool clientReady: !!(st && st.agentClientConfigured)
    readonly property string clientIdMasked: (st && st.agentClientIdMasked) ? st.agentClientIdMasked : ""
    readonly property var mcpAccounts: (st && st.accounts) ? st.accounts : []
    readonly property bool anyAccountReady: {
        for (let i = 0; i < mcpAccounts.length; i++) {
            if (mcpAccounts[i] && mcpAccounts[i].ready)
                return true;
        }
        return false;
    }

    property string copiedCmd: ""
    property bool showClientForm: false
    property string agentJsonPath: ""
    property string agentClientId: ""
    property string agentClientSecret: ""
    property bool setupInProgress: false
    property string setupError: ""
    property bool authInProgress: false
    property string pendingState: ""
    property string pendingAuthUrl: ""
    property bool testInProgress: false
    property string statusNotice: ""
    property bool statusNoticeIsError: false
    property var testResults: []

    Timer {
        id: copyTimer
        interval: 1800
        repeat: false
        onTriggered: mcpPage.copiedCmd = ""
    }

    function copyCommand(cmd) {
        DankMailService.copyText(cmd);
        copiedCmd = cmd;
        copyTimer.restart();
    }

    function cancelPendingAuth() {
        if (pendingState !== "") {
            DankMailService.cancelFlow(pendingState);
            pendingState = "";
        }
        pendingAuthUrl = "";
        authInProgress = false;
    }

    function saveClient2() {
        if (setupInProgress)
            return;
        setupError = "";
        statusNotice = "";
        setupInProgress = true;
        DankMailService.setupMCPAgentClient(agentClientId.trim(), agentClientSecret.trim(), agentJsonPath.trim(), res => {
            setupInProgress = false;
            if (res && res.error) {
                setupError = res.error;
                return;
            }
            showClientForm = false;
            agentClientId = "";
            agentClientSecret = "";
            agentJsonPath = "";
            statusNoticeIsError = false;
            statusNotice = I18n.tr("Client 2 saved. Now authorize each Gmail account you want AI agents to access.", "mcp");
        });
    }

    function startAgentAuthorize() {
        if (authInProgress || !clientReady)
            return;
        statusNotice = "";
        testResults = [];
        authInProgress = true;
        DankMailService.startMCPAuthFlow(res => {
            if (!res || res.error) {
                authInProgress = false;
                statusNoticeIsError = true;
                statusNotice = (res && res.error) ? res.error : I18n.tr("Could not start Gmail MCP authorization.", "mcp");
                return;
            }
            pendingState = res.state || "";
            pendingAuthUrl = res.authUrl || "";
            if (pendingAuthUrl !== "")
                DankMailService.openExternalUrl(pendingAuthUrl);
            DankMailService.completeMCPAuthFlow(pendingState, done => {
                authInProgress = false;
                pendingState = "";
                pendingAuthUrl = "";
                if (!done || done.error) {
                    statusNoticeIsError = true;
                    statusNotice = (done && done.error) ? done.error : I18n.tr("Gmail MCP authorization failed.", "mcp");
                    return;
                }
                statusNoticeIsError = false;
                statusNotice = I18n.tr("Authorized %1 for Gmail MCP.", "mcp").arg(done.email || "Gmail");
            });
        });
    }

    function runTest(email) {
        if (testInProgress)
            return;
        statusNotice = "";
        testResults = [];
        testInProgress = true;
        DankMailService.testMCPAuth(email || "", res => {
            testInProgress = false;
            if (!res || res.error) {
                statusNoticeIsError = true;
                statusNotice = (res && res.error) ? res.error : I18n.tr("Gmail MCP connectivity test failed.", "mcp");
                return;
            }
            const rows = res.results || [];
            testResults = rows;
            const allOk = rows.length > 0 && rows.every(r => !!r.ok);
            statusNoticeIsError = !allOk;
            statusNotice = allOk
                ? I18n.tr("All tested Gmail MCP accounts passed live checks.", "mcp")
                : I18n.tr("One or more accounts failed the live Gmail MCP check.", "mcp");
        });
    }

    function disconnectAccount(email) {
        if (!email)
            return;
        statusNotice = "";
        testResults = [];
        DankMailService.logoutMCPAuth(email, res => {
            if (res && res.error) {
                statusNoticeIsError = true;
                statusNotice = res.error;
                return;
            }
            statusNoticeIsError = false;
            statusNotice = I18n.tr("Removed AI-agent MCP token for %1 (desktop mail untouched).", "mcp").arg(email);
        });
    }

    DankFlickable {
        id: mcpFlick
        anchors.fill: parent
        contentWidth: width
        contentHeight: mcpColumn.implicitHeight + Theme.spacingM
        clip: true

        ColumnLayout {
            id: mcpColumn
            width: mcpFlick.width
            spacing: Theme.spacingL

            // ---- 1. Live Gmail MCP Status ------------------------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: statusSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: statusSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        DankIcon {
                            name: "smart_toy"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Gmail MCP Status", "mcp")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }

                        DankButton {
                            visible: mcpPage.anyAccountReady
                            enabled: !mcpPage.testInProgress
                            busy: mcpPage.testInProgress
                            text: mcpPage.testInProgress ? I18n.tr("Testing…", "mcp") : I18n.tr("Test connection", "mcp")
                            iconName: "check_circle"
                            buttonHeight: 28
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: mcpPage.runTest("")
                        }

                        DankActionButton {
                            iconName: "refresh"
                            iconColor: Theme.surfaceTextMedium
                            buttonSize: 28
                            iconSize: 16
                            onClicked: DankMailService.refreshMCPStatus()
                        }
                    }

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        Rectangle {
                            width: 8
                            height: 8
                            radius: 4
                            color: mcpPage.clientReady ? Theme.success : Theme.warning
                        }

                        StyledText {
                            text: I18n.tr("AI-agent OAuth client (Client 2)", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            font.weight: Font.Medium
                            color: Theme.surfaceText
                        }

                        Item {
                            Layout.fillWidth: true
                        }

                        StyledText {
                            text: mcpPage.clientReady
                                ? I18n.tr("Configured (%1)", "mcp").arg(mcpPage.clientIdMasked)
                                : I18n.tr("Not configured yet", "mcp")
                            font.family: mcpPage.clientReady ? Theme.monoFontFamily : Theme.fontFamily
                            font.pixelSize: Theme.fontSizeSmall
                            color: mcpPage.clientReady ? Theme.success : Theme.warning
                        }

                        DankButton {
                            visible: mcpPage.clientReady
                            text: mcpPage.showClientForm ? I18n.tr("Hide form", "mcp") : I18n.tr("Replace client", "mcp")
                            buttonHeight: 26
                            horizontalPadding: Theme.spacingS
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: mcpPage.showClientForm = !mcpPage.showClientForm
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        visible: mcpPage.mcpAccounts.length === 0
                        text: I18n.tr("No Gmail accounts detected yet. Add your Gmail account first with Client 1 (Add account), or use Authorize Gmail account below for MCP-only access. IMAP and Microsoft Graph accounts work in dmail mcp automatically without a second OAuth client.", "mcp")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        visible: mcpPage.mcpAccounts.length > 0
                        spacing: Theme.spacingXS

                        Repeater {
                            model: mcpPage.mcpAccounts

                            delegate: StyledRect {
                                id: mcpAcctRow
                                required property var modelData
                                Layout.fillWidth: true
                                implicitHeight: acctRowInner.implicitHeight + Theme.spacingS * 2
                                radius: Theme.cornerRadiusSmall
                                color: Theme.surfaceContainer

                                RowLayout {
                                    id: acctRowInner
                                    anchors.fill: parent
                                    anchors.margins: Theme.spacingS
                                    spacing: Theme.spacingS

                                    Rectangle {
                                        width: 8
                                        height: 8
                                        radius: 4
                                        color: mcpAcctRow.modelData.ready ? Theme.success : Theme.warning
                                    }

                                    StyledText {
                                        Layout.fillWidth: true
                                        text: mcpAcctRow.modelData.email
                                        elide: Text.ElideMiddle
                                        font.pixelSize: Theme.fontSizeSmall
                                        font.weight: Font.Medium
                                        color: Theme.surfaceText
                                    }

                                    Rectangle {
                                        width: epText.implicitWidth + Theme.spacingM
                                        height: 22
                                        radius: 11
                                        color: Theme.surfaceContainerHigh

                                        StyledText {
                                            id: epText
                                            anchors.centerIn: parent
                                            text: mcpAcctRow.modelData.endpoint || "auto"
                                            font.family: Theme.monoFontFamily
                                            font.pixelSize: Theme.fontSizeSmall
                                            color: Theme.surfaceTextMedium
                                        }
                                    }

                                    Rectangle {
                                        width: readyLabel.implicitWidth + Theme.spacingM
                                        height: 22
                                        radius: 11
                                        color: Theme.withAlpha(mcpAcctRow.modelData.ready ? Theme.success : Theme.warning, 0.16)

                                        StyledText {
                                            id: readyLabel
                                            anchors.centerIn: parent
                                            text: mcpAcctRow.modelData.ready
                                                ? I18n.tr("Ready", "mcp")
                                                : I18n.tr("Login required", "mcp")
                                            font.pixelSize: Theme.fontSizeSmall
                                            font.weight: Font.Medium
                                            color: mcpAcctRow.modelData.ready ? Theme.success : Theme.warning
                                        }
                                    }

                                    DankButton {
                                        visible: mcpPage.clientReady && !mcpAcctRow.modelData.ready
                                        enabled: !mcpPage.authInProgress
                                        text: I18n.tr("Authorize", "mcp")
                                        iconName: "open_in_new"
                                        buttonHeight: 26
                                        horizontalPadding: Theme.spacingS
                                        backgroundColor: Theme.primary
                                        textColor: Theme.primaryText
                                        onClicked: mcpPage.startAgentAuthorize()
                                    }

                                    DankActionButton {
                                        visible: mcpPage.clientReady && mcpAcctRow.modelData.ready
                                        enabled: !mcpPage.authInProgress
                                        iconName: "key"
                                        iconColor: Theme.surfaceTextMedium
                                        buttonSize: 26
                                        iconSize: 15
                                        onClicked: mcpPage.startAgentAuthorize()
                                    }

                                    DankActionButton {
                                        visible: mcpAcctRow.modelData.ready
                                        enabled: !mcpPage.authInProgress
                                        iconName: "link_off"
                                        iconColor: Theme.error
                                        buttonSize: 26
                                        iconSize: 15
                                        onClicked: mcpPage.disconnectAccount(mcpAcctRow.modelData.email)
                                    }
                                }
                            }
                        }
                    }

                    // Browser-wait bar during Client 2 OAuth consent.
                    StyledRect {
                        visible: mcpPage.authInProgress
                        Layout.fillWidth: true
                        implicitHeight: waitCol.implicitHeight + Theme.spacingM * 2
                        radius: Theme.cornerRadiusSmall
                        color: Theme.surfaceContainer

                        ColumnLayout {
                            id: waitCol
                            anchors.fill: parent
                            anchors.margins: Theme.spacingM
                            spacing: Theme.spacingS

                            RowLayout {
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                DankSpinner {}

                                StyledText {
                                    Layout.fillWidth: true
                                    text: I18n.tr("Waiting for you to authorize Gmail MCP in the browser…", "mcp")
                                    font.pixelSize: Theme.fontSizeSmall
                                    color: Theme.surfaceText
                                    wrapMode: Text.WordWrap
                                }
                            }

                            RowLayout {
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                DankButton {
                                    visible: mcpPage.pendingAuthUrl !== ""
                                    text: I18n.tr("Reopen consent page", "mcp")
                                    iconName: "open_in_new"
                                    buttonHeight: 30
                                    horizontalPadding: Theme.spacingM
                                    backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                                    textColor: Theme.surfaceText
                                    onClicked: DankMailService.openExternalUrl(mcpPage.pendingAuthUrl)
                                }

                                DankButton {
                                    text: I18n.tr("Cancel", "mcp")
                                    buttonHeight: 30
                                    horizontalPadding: Theme.spacingM
                                    backgroundColor: Theme.withAlpha(Theme.error, 0.14)
                                    textColor: Theme.error
                                    onClicked: mcpPage.cancelPendingAuth()
                                }
                            }
                        }
                    }

                    RowLayout {
                        Layout.fillWidth: true
                        visible: mcpPage.clientReady && !mcpPage.authInProgress
                        spacing: Theme.spacingS

                        DankButton {
                            text: I18n.tr("Authorize Gmail account", "mcp")
                            iconName: "open_in_new"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.primary
                            textColor: Theme.primaryText
                            onClicked: mcpPage.startAgentAuthorize()
                        }
                    }

                    StyledText {
                        visible: mcpPage.statusNotice !== ""
                        Layout.fillWidth: true
                        text: mcpPage.statusNotice
                        font.pixelSize: Theme.fontSizeSmall
                        color: mcpPage.statusNoticeIsError ? Theme.error : Theme.success
                        wrapMode: Text.WordWrap
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        visible: mcpPage.testResults.length > 0
                        spacing: Theme.spacingXS

                        Repeater {
                            model: mcpPage.testResults

                            delegate: StyledText {
                                required property var modelData
                                Layout.fillWidth: true
                                font.family: Theme.monoFontFamily
                                font.pixelSize: Theme.fontSizeSmall
                                color: modelData.ok ? Theme.success : Theme.error
                                wrapMode: Text.WordWrap
                                text: modelData.ok
                                    ? I18n.tr("OK %1 · %2 · %3 tools · %4 labels · %5 ms", "mcp")
                                        .arg(modelData.email)
                                        .arg(modelData.endpoint)
                                        .arg(modelData.tools)
                                        .arg(modelData.labels)
                                        .arg(modelData.latencyMs)
                                    : modelData.error
                            }
                        }
                    }
                }
            }

            // ---- 2. In-app Client 2 Configuration Form -----------------
            StyledRect {
                visible: !mcpPage.clientReady || mcpPage.showClientForm
                Layout.fillWidth: true
                implicitHeight: setupFormCol.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: setupFormCol
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "build"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Configure Client 2 (AI-agent OAuth)", "mcp")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Only needed if you connect AI agents (Claude Code, Gemini, Hermes, OpenCode) to Gmail via dmail mcp. Reuses the same Google Cloud project as Client 1, with billing disabled.", "mcp")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingXS

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("1. Enable Gmail API and Gmail MCP Service (gmailmcp.googleapis.com) in Google Cloud Console.", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("2. Under Data Access, add openid, userinfo.email, gmail.modify, gmail.labels, and gmail.send, then publish Audience (External → Publish app; leave App logo empty to avoid verification and 7-day token expiry).", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("3. In Google Cloud Console (Google Auth Platform → Clients), create a SECOND Desktop app OAuth client with “Use this client for an AI-powered agent” checked and download its JSON.", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("4. Import that client_secret_*.json (or paste Client ID and Client Secret) below and click Save Client 2.", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }
                    }

                    Flow {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        DankButton {
                            text: I18n.tr("Enable Gmail MCP API", "mcp")
                            iconName: "open_in_new"
                            buttonHeight: 32
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(mcpPage.gmailMcpApiUrl)
                        }

                        DankButton {
                            text: I18n.tr("Google Auth Clients", "mcp")
                            iconName: "vpn_key"
                            buttonHeight: 32
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(mcpPage.clientsUrl)
                        }
                    }

                    StyledRect {
                        Layout.fillWidth: true
                        implicitHeight: mcpJsonCol.implicitHeight + Theme.spacingM * 2
                        color: mcpJsonDrop.containsDrag ? Theme.primaryBackground : Theme.surfaceContainer
                        border.width: mcpJsonDrop.containsDrag ? 2 : 1
                        border.color: mcpJsonDrop.containsDrag ? Theme.primary : Theme.outlineMedium
                        radius: Theme.cornerRadiusSmall

                        ColumnLayout {
                            id: mcpJsonCol
                            anchors.left: parent.left
                            anchors.right: parent.right
                            anchors.verticalCenter: parent.verticalCenter
                            anchors.margins: Theme.spacingM
                            spacing: Theme.spacingXS

                            RowLayout {
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                DankTextField {
                                    Layout.fillWidth: true
                                    placeholderText: I18n.tr("Path to agent client_secret_*.json", "mcp")
                                    text: mcpPage.agentJsonPath
                                    onTextChanged: mcpPage.agentJsonPath = text
                                }

                                DankButton {
                                    text: I18n.tr("Import JSON", "mcp")
                                    iconName: "folder_open"
                                    buttonHeight: 36
                                    horizontalPadding: Theme.spacingM
                                    backgroundColor: Theme.surfaceContainerHigh
                                    textColor: Theme.surfaceText
                                    onClicked: mcpJsonPicker.openSingle([".json"])
                                }
                            }

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("Drop the Client 2 JSON here or browse for it. Secrets stay in your keyring / protected store.", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                color: mcpJsonDrop.containsDrag ? Theme.primary : Theme.surfaceTextMedium
                                wrapMode: Text.WordWrap
                            }
                        }

                        DropArea {
                            id: mcpJsonDrop
                            anchors.fill: parent
                            onDropped: drop => {
                                if (drop.hasUrls && drop.urls.length > 0) {
                                    mcpPage.agentJsonPath = String(drop.urls[0]);
                                    drop.accept();
                                }
                            }
                        }
                    }

                    DankTextField {
                        Layout.fillWidth: true
                        placeholderText: I18n.tr("Client ID (Client 2)", "mcp")
                        text: mcpPage.agentClientId
                        onTextChanged: mcpPage.agentClientId = text
                    }

                    DankTextField {
                        Layout.fillWidth: true
                        placeholderText: I18n.tr("Client Secret (Client 2)", "mcp")
                        text: mcpPage.agentClientSecret
                        echoMode: TextInput.Password
                        onTextChanged: mcpPage.agentClientSecret = text
                    }

                    StyledText {
                        visible: mcpPage.setupError !== ""
                        Layout.fillWidth: true
                        text: mcpPage.setupError
                        color: Theme.error
                        font.pixelSize: Theme.fontSizeSmall
                        wrapMode: Text.WordWrap
                    }

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        readonly property bool saveReady: !mcpPage.setupInProgress && (mcpPage.agentJsonPath.trim() !== "" || mcpPage.agentClientId.trim().startsWith("{") || (mcpPage.agentClientId.trim() !== "" && mcpPage.agentClientSecret.trim() !== ""))

                        DankButton {
                            enabled: parent.saveReady
                            busy: mcpPage.setupInProgress
                            text: mcpPage.setupInProgress ? I18n.tr("Saving…", "mcp") : I18n.tr("Save Client 2", "mcp")
                            iconName: "save"
                            buttonHeight: 36
                            horizontalPadding: Theme.spacingL
                            backgroundColor: Theme.primary
                            textColor: Theme.primaryText
                            onClicked: mcpPage.saveClient2()
                        }

                        Item {
                            Layout.fillWidth: true
                        }
                    }
                }
            }

            // ---- 3. Dual OAuth Architecture (When / Why) ---------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: splitSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: splitSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "vpn_key"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Two separate Google OAuth clients", "mcp")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Google requires AI agents to use the official Gmail MCP gateway (gmailmcp.googleapis.com) instead of wrapping desktop REST or IMAP traffic. Both Desktop app clients can live in the same Google Cloud project with billing disabled (Standard Tier).", "mcp")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    StyledRect {
                        Layout.fillWidth: true
                        implicitHeight: c1Col.implicitHeight + Theme.spacingM * 2
                        radius: Theme.cornerRadiusSmall
                        color: Theme.surfaceContainer

                        ColumnLayout {
                            id: c1Col
                            anchors.fill: parent
                            anchors.margins: Theme.spacingM
                            spacing: Theme.spacingXS

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("Client 1 — Desktop mail accounts (set up FIRST)", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                font.weight: Font.DemiBold
                                color: Theme.surfaceText
                            }

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("In Google Cloud Console (Google Auth Platform → Clients), leave “Use this client for an AI-powered agent” UNCHECKED when creating this Desktop app client. Set up via Add account or dmail account setup google + dmail account add google. Powers desktop sync, the DankBar widget, CLI, and attachments.", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                                wrapMode: Text.WordWrap
                            }
                        }
                    }

                    StyledRect {
                        Layout.fillWidth: true
                        implicitHeight: c2Col.implicitHeight + Theme.spacingM * 2
                        radius: Theme.cornerRadiusSmall
                        color: Theme.surfaceContainer

                        ColumnLayout {
                            id: c2Col
                            anchors.fill: parent
                            anchors.margins: Theme.spacingM
                            spacing: Theme.spacingXS

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("Client 2 — AI agents / dmail mcp (optional, set up AFTERWARDS)", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                font.weight: Font.DemiBold
                                color: Theme.primary
                            }

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("In Google Cloud Console (Google Auth Platform → Clients), create a SECOND Desktop app client with “Use this client for an AI-powered agent” CHECKED and Gmail MCP Service enabled, then configure it above or via dmail mcp auth setup and dmail mcp auth login.", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                                wrapMode: Text.WordWrap
                            }
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Microsoft Graph and IMAP/SMTP accounts use their normal account setup and work in dmail mcp automatically without a second OAuth client.", "mcp")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }
                }
            }

            // ---- 4. Register AI Client & CLI / SSH Commands ------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: stepsSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: stepsSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "terminal"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Connect your AI client & CLI / SSH commands", "mcp")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("After Client 2 is saved and authorized above, register dmail mcp in your AI client (pass --no-browser on SSH/headless hosts, or --mode draft --gmail-endpoint v1self --no-daemon on unattended servers):", "mcp")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingXS

                        Repeater {
                            model: [
                                "claude mcp add --scope user dux-mail -- dmail mcp",
                                "dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json",
                                "dmail mcp auth login --no-browser",
                                "dmail mcp auth test"
                            ]

                            delegate: StyledRect {
                                id: cmdRow
                                required property var modelData
                                Layout.fillWidth: true
                                implicitHeight: cmdRowInner.implicitHeight + Theme.spacingXS * 2
                                radius: Theme.cornerRadiusSmall
                                color: Theme.surfaceContainer

                                RowLayout {
                                    id: cmdRowInner
                                    anchors.fill: parent
                                    anchors.leftMargin: Theme.spacingM
                                    anchors.rightMargin: Theme.spacingXS
                                    anchors.topMargin: Theme.spacingXS
                                    anchors.bottomMargin: Theme.spacingXS
                                    spacing: Theme.spacingS

                                    StyledText {
                                        Layout.fillWidth: true
                                        text: cmdRow.modelData
                                        font.family: Theme.monoFontFamily
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.surfaceText
                                        elide: Text.ElideMiddle
                                    }

                                    DankActionButton {
                                        iconName: mcpPage.copiedCmd === cmdRow.modelData ? "check" : "content_copy"
                                        iconColor: mcpPage.copiedCmd === cmdRow.modelData ? Theme.success : Theme.surfaceTextMedium
                                        buttonSize: 28
                                        iconSize: 16
                                        onClicked: mcpPage.copyCommand(cmdRow.modelData)
                                    }
                                }
                            }
                        }
                    }

                    Flow {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        DankButton {
                            text: I18n.tr("Full MCP guide", "mcp")
                            iconName: "menu_book"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(mcpPage.mcpDocsUrl)
                        }
                    }
                }
            }
        }
    }

    FilePickerModal {
        id: mcpJsonPicker
        onFilesSelected: paths => {
            if (paths.length > 0)
                mcpPage.agentJsonPath = paths[0];
        }
    }
}
