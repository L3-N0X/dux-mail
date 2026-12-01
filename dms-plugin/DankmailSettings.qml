import QtQuick
import qs.Common
import qs.DCommon.Widgets
import qs.Modules.Plugins

PluginSettings {
    id: root
    pluginId: "dankmailUnread"

    StyledText {
        width: parent.width
        text: I18n.trFor("dankmailUnread", "Dux Mail")
        font.pixelSize: Theme.fontSizeLarge
        font.weight: Font.Medium
        color: Theme.surfaceText
    }

    StyledText {
        width: parent.width
        text: I18n.trFor("dankmailUnread", "Live unread badge and triage popout for Dux Mail. Left click opens the popout, middle click toggles the app, and right click syncs.")
        font.pixelSize: Theme.fontSizeSmall
        color: Theme.surfaceVariantText
        wrapMode: Text.WordWrap
    }

    ToggleSetting {
        settingKey: "hideWhenZero"
        label: I18n.trFor("dankmailUnread", "Hide when inbox is clear")
        description: I18n.trFor("dankmailUnread", "Collapse the pill while there is no unread mail")
        defaultValue: false
    }

    ToggleSetting {
        settingKey: "showDndDot"
        label: I18n.trFor("dankmailUnread", "Do-not-disturb indicator")
        description: I18n.trFor("dankmailUnread", "Show a small dot while Dux Mail's DND mode is active")
        defaultValue: true
    }

    Rectangle {
        width: parent.width
        implicitHeight: setupCol.implicitHeight + Theme.spacingL * 2
        radius: Theme.cornerRadius
        color: Theme.surfaceContainerHigh

        Column {
            id: setupCol
            anchors {
                left: parent.left
                right: parent.right
                top: parent.top
                margins: Theme.spacingL
            }
            spacing: Theme.spacingM

            Row {
                width: parent.width
                spacing: Theme.spacingS

                DIcon {
                    name: "smart_toy"
                    size: Theme.iconSizeSmall
                    color: Theme.primary
                    anchors.verticalCenter: parent.verticalCenter
                }

                StyledText {
                    text: I18n.trFor("dankmailUnread", "Setup: install, accounts & Gmail MCP")
                    font.pixelSize: Theme.fontSizeMedium
                    font.weight: Font.Medium
                    color: Theme.surfaceText
                    anchors.verticalCenter: parent.verticalCenter
                }
            }

            Column {
                width: parent.width
                spacing: Theme.spacingXS

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "1. Install Dux Mail (dmail) & dependencies")
                    font.pixelSize: Theme.fontSizeSmall
                    font.weight: Font.Medium
                    color: Theme.surfaceText
                    wrapMode: Text.WordWrap
                }

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "This plugin cannot work without the Dux Mail app (dmail daemon). Runtime dependencies: quickshell, xdg-utils, and optional gnome-keyring (source builds also need go >= 1.25 and git). Arch/AUR: paru -S dux-mail && systemctl --user enable --now dmail. From source: git clone https://github.com/arqueon/dux-mail && cd dux-mail && make build && make install PREFIX=~/.local && make install-systemd && systemctl --user enable --now dmail.")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    wrapMode: Text.WordWrap
                }
            }

            Column {
                width: parent.width
                spacing: Theme.spacingXS

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "2. Desktop mail accounts (Client 1 OAuth)")
                    font.pixelSize: Theme.fontSizeSmall
                    font.weight: Font.Medium
                    color: Theme.surfaceText
                    wrapMode: Text.WordWrap
                }

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "Open Dux Mail (Add account) or run dmail account setup google + dmail account add google. For Gmail desktop sync, create a Desktop OAuth client in Google Cloud Console (Google Auth Platform → Clients) with “Use this client for an AI-powered agent” unchecked. Microsoft Graph and IMAP/SMTP accounts are configured here too.")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    wrapMode: Text.WordWrap
                }
            }

            Column {
                width: parent.width
                spacing: Theme.spacingXS

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "3. AI agents / dmail mcp (Client 2 OAuth)")
                    font.pixelSize: Theme.fontSizeSmall
                    font.weight: Font.Medium
                    color: Theme.primary
                    wrapMode: Text.WordWrap
                }

                StyledText {
                    width: parent.width
                    text: I18n.trFor("dankmailUnread", "Optional, set up AFTER adding your Gmail account — only needed if you connect AI agents (dmail mcp) to Gmail. In Google Cloud Console (Google Auth Platform → Clients), create a second Desktop OAuth client with “Use this client for an AI-powered agent” checked and Gmail MCP Service (gmailmcp.googleapis.com) enabled (same Google Cloud project works, with billing disabled). Import its JSON and authorize accounts directly inside Dux Mail under Settings → AI / MCP — or run dmail mcp auth setup --client-json <file>, dmail mcp auth login, and dmail mcp auth test. Microsoft Graph and IMAP accounts work automatically with no second OAuth client.")
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    wrapMode: Text.WordWrap
                }
            }

            Flow {
                width: parent.width
                spacing: Theme.spacingS

                DButton {
                    variant: "tonal"
                    iconName: "download"
                    text: I18n.trFor("dankmailUnread", "Install & dependencies")
                    onClicked: Qt.openUrlExternally("https://github.com/arqueon/dux-mail#installation")
                }

                DButton {
                    variant: "tonal"
                    iconName: "mail"
                    text: I18n.trFor("dankmailUnread", "Gmail accounts guide")
                    onClicked: Qt.openUrlExternally("https://github.com/arqueon/dux-mail/blob/main/docs/gmail-setup.md")
                }

                DButton {
                    variant: "tonal"
                    iconName: "smart_toy"
                    text: I18n.trFor("dankmailUnread", "Gmail MCP guide")
                    onClicked: Qt.openUrlExternally("https://github.com/arqueon/dux-mail/blob/main/docs/gmail-mcp-setup.md")
                }
            }
        }
    }
}
