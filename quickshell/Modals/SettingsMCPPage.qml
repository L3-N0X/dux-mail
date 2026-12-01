import QtQuick
import QtQuick.Layouts
import qs.Common
import qs.Services
import qs.Widgets

// AI / MCP setup & live status inside SettingsModal: shows Client 2 and
// per-account gmailmcp readiness alongside clear Client 1 vs Client 2 guidance.
Item {
    id: mcpPage

    readonly property string gmailMcpApiUrl: "https://console.cloud.google.com/apis/library/gmailmcp.googleapis.com"
    readonly property string clientsUrl: "https://console.cloud.google.com/auth/clients"
    readonly property string mcpDocsUrl: "https://github.com/arqueon/dux-mail/blob/main/docs/gmail-mcp-setup.md"

    readonly property var st: DankMailService.mcpStatus
    readonly property bool clientReady: !!(st && st.agentClientConfigured)
    readonly property string clientIdMasked: (st && st.agentClientIdMasked) ? st.agentClientIdMasked : ""
    readonly property var mcpAccounts: (st && st.accounts) ? st.accounts : []

    property string copiedCmd: ""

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

            // ---- Live Gmail MCP Status --------------------------------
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
                        spacing: Theme.spacingM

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
                    }

                    StyledText {
                        Layout.fillWidth: true
                        visible: mcpPage.mcpAccounts.length === 0
                        text: I18n.tr("No Gmail accounts detected. IMAP and Microsoft Graph accounts work in dmail mcp automatically without a second OAuth client.", "mcp")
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
                                }
                            }
                        }
                    }
                }
            }

            // ---- Dual OAuth Architecture ------------------------------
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
                                text: I18n.tr("Client 1 — Desktop mail accounts", "mcp")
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
                                text: I18n.tr("Client 2 — AI agents (dmail mcp)", "mcp")
                                font.pixelSize: Theme.fontSizeSmall
                                font.weight: Font.DemiBold
                                color: Theme.primary
                            }

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("In Google Cloud Console (Google Auth Platform → Clients), create a SECOND Desktop app client with “Use this client for an AI-powered agent” CHECKED and Gmail MCP Service enabled, then configure it via dmail mcp auth setup and dmail mcp auth login.", "mcp")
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

            // ---- Step-by-step setup & copyable commands ----------------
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
                            text: I18n.tr("Step-by-step setup & commands", "mcp")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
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
                            text: I18n.tr("4. Save Client 2, authorize each Gmail account (pass --no-browser on SSH/headless hosts), and verify live connectivity:", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("5. Register dmail mcp in your AI client (on unattended servers use dmail mcp --mode draft --gmail-endpoint v1self --no-daemon).", "mcp")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                            wrapMode: Text.WordWrap
                        }
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingXS

                        Repeater {
                            model: [
                                "dmail mcp auth setup --client-json ~/Downloads/agent_client_secret.json",
                                "dmail mcp auth login",
                                "dmail mcp auth test",
                                "claude mcp add --scope user dux-mail -- dmail mcp"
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
                            text: I18n.tr("Enable Gmail MCP API", "mcp")
                            iconName: "open_in_new"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(mcpPage.gmailMcpApiUrl)
                        }

                        DankButton {
                            text: I18n.tr("Google Auth Clients", "mcp")
                            iconName: "vpn_key"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(mcpPage.clientsUrl)
                        }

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
}
