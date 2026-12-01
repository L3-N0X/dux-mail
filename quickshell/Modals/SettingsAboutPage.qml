import QtQuick
import QtQuick.Layouts
import qs.Common
import qs.Services
import qs.Widgets

// About page inside SettingsModal: app overview, build and daemon
// runtime details, external links, diagnostics copy, and license credits.
Item {
    id: aboutPage

    readonly property string repoUrl: "https://github.com/arqueon/dux-mail"
    readonly property string releasesUrl: repoUrl + "/releases"
    readonly property string mcpDocsUrl: repoUrl + "/blob/main/docs/gmail-mcp-setup.md"
    readonly property string issuesUrl: repoUrl + "/issues"
    readonly property string licenseUrl: repoUrl + "/blob/main/LICENSE"

    property bool copiedDiagnostic: false

    readonly property string versionDisplay: {
        const v = DankMailService.daemonVersion;
        if (!v)
            return I18n.tr("Daemon offline", "about");
        if (v === "dev")
            return "dev";
        if (/^\d/.test(v))
            return "v" + v;
        return v;
    }

    readonly property bool hasCommit: !!DankMailService.daemonCommit
        && DankMailService.daemonCommit !== "none"
        && DankMailService.daemonCommit !== "release"

    readonly property bool hasBuildTime: !!DankMailService.daemonBuildTime
        && DankMailService.daemonBuildTime !== "unknown"

    readonly property string formattedBuildTime: {
        if (!hasBuildTime)
            return "";
        const dt = new Date(DankMailService.daemonBuildTime);
        if (isNaN(dt.getTime()))
            return DankMailService.daemonBuildTime;
        return Qt.formatDateTime(dt, "yyyy-MM-dd HH:mm");
    }

    function copyDiagnostics() {
        const parts = ["Dux Mail " + versionDisplay];
        if (hasCommit)
            parts.push("(" + DankMailService.daemonCommit + ")");
        const line = parts.join(" ")
            + " · API " + (DankMailService.apiVersion > 0 ? ("v" + DankMailService.apiVersion) : "?")
            + " · " + (DankMailService.connected ? "connected" : "offline")
            + " · " + DankMailService.accounts.length + " accounts";
        DankMailService.copyText(line);
        copiedDiagnostic = true;
        copyResetTimer.restart();
    }

    Timer {
        id: copyResetTimer
        interval: 1800
        repeat: false
        onTriggered: aboutPage.copiedDiagnostic = false
    }

    DankFlickable {
        id: aboutFlick
        anchors.fill: parent
        contentWidth: width
        contentHeight: aboutColumn.implicitHeight + Theme.spacingM
        clip: true

        ColumnLayout {
            id: aboutColumn
            width: aboutFlick.width
            spacing: Theme.spacingL

            // ---- Header & links ----------------------------------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: headerCard.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: headerCard
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingL

                        Image {
                            Layout.preferredWidth: 56
                            Layout.preferredHeight: 56
                            source: Qt.resolvedUrl("../assets/duxmail.svg")
                            sourceSize: Qt.size(112, 112)
                            fillMode: Image.PreserveAspectFit
                            smooth: true
                            mipmap: true
                        }

                        ColumnLayout {
                            Layout.fillWidth: true
                            spacing: Theme.spacingXS

                            RowLayout {
                                Layout.fillWidth: true
                                spacing: Theme.spacingS

                                StyledText {
                                    text: "Dux Mail"
                                    font.pixelSize: Theme.fontSizeXLarge
                                    font.weight: Font.Bold
                                    color: Theme.surfaceText
                                }

                                Rectangle {
                                    width: versionBadgeText.implicitWidth + Theme.spacingM * 2
                                    height: 24
                                    radius: 12
                                    color: Theme.primaryContainer

                                    StyledText {
                                        id: versionBadgeText
                                        anchors.centerIn: parent
                                        text: aboutPage.versionDisplay
                                        font.pixelSize: Theme.fontSizeSmall
                                        font.weight: Font.DemiBold
                                        color: Theme.onPrimaryContainer
                                    }
                                }

                                Rectangle {
                                    visible: aboutPage.hasCommit
                                    width: commitBadgeText.implicitWidth + Theme.spacingS * 2
                                    height: 24
                                    radius: 12
                                    color: Theme.surfaceContainer

                                    StyledText {
                                        id: commitBadgeText
                                        anchors.centerIn: parent
                                        text: DankMailService.daemonCommit
                                        font.family: Theme.monoFontFamily
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.surfaceTextMedium
                                    }
                                }
                            }

                            StyledText {
                                Layout.fillWidth: true
                                text: I18n.tr("Multi-account Linux mail app with Go daemon, Quickshell UI, and native MCP server.", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                                wrapMode: Text.WordWrap
                            }
                        }
                    }

                    Flow {
                        Layout.fillWidth: true
                        spacing: Theme.spacingS

                        DankButton {
                            text: I18n.tr("GitHub", "about")
                            iconName: "code"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(aboutPage.repoUrl)
                        }

                        DankButton {
                            text: I18n.tr("Releases", "about")
                            iconName: "new_releases"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(aboutPage.releasesUrl)
                        }

                        DankButton {
                            text: I18n.tr("MCP Guide", "about")
                            iconName: "smart_toy"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(aboutPage.mcpDocsUrl)
                        }

                        DankButton {
                            text: I18n.tr("Issues", "about")
                            iconName: "bug_report"
                            buttonHeight: 34
                            horizontalPadding: Theme.spacingM
                            backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                            textColor: Theme.surfaceText
                            onClicked: DankMailService.openExternalUrl(aboutPage.issuesUrl)
                        }
                    }
                }
            }

            // ---- Project overview --------------------------------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: aboutSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: aboutSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingS

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "info"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("About", "about")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Built with Go and Quickshell (Qt 6) for the Dux Shell desktop. Supports Gmail (REST desktop sync and the official Google Workspace Gmail MCP gateway), Microsoft Graph, and IMAP/SMTP.", "about")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }
                }
            }

            // ---- Daemon & runtime status -------------------------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: daemonSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: daemonSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "dns"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("Daemon", "about")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }

                        DankActionButton {
                            iconName: aboutPage.copiedDiagnostic ? "check" : "content_copy"
                            iconColor: aboutPage.copiedDiagnostic ? Theme.success : Theme.surfaceTextMedium
                            buttonSize: 28
                            iconSize: 16
                            onClicked: aboutPage.copyDiagnostics()
                        }
                    }

                    Flow {
                        Layout.fillWidth: true
                        spacing: Theme.spacingXL

                        Column {
                            spacing: 2

                            StyledText {
                                text: I18n.tr("Version", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                            }

                            StyledText {
                                text: DankMailService.daemonVersion || "—"
                                font.pixelSize: Theme.fontSizeMedium
                                font.weight: Font.Medium
                                color: Theme.surfaceText
                            }
                        }

                        Column {
                            visible: aboutPage.hasCommit
                            spacing: 2

                            StyledText {
                                text: I18n.tr("Commit", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                            }

                            StyledText {
                                text: DankMailService.daemonCommit
                                font.family: Theme.monoFontFamily
                                font.pixelSize: Theme.fontSizeMedium
                                font.weight: Font.Medium
                                color: Theme.surfaceText
                            }
                        }

                        Column {
                            spacing: 2

                            StyledText {
                                text: I18n.tr("API", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                            }

                            StyledText {
                                text: DankMailService.apiVersion > 0 ? ("v" + DankMailService.apiVersion) : "—"
                                font.pixelSize: Theme.fontSizeMedium
                                font.weight: Font.Medium
                                color: Theme.surfaceText
                            }
                        }

                        Column {
                            spacing: 2

                            StyledText {
                                text: I18n.tr("Status", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                            }

                            Row {
                                spacing: 6

                                Rectangle {
                                    width: 8
                                    height: 8
                                    radius: 4
                                    color: DankMailService.connected ? Theme.success : Theme.error
                                    anchors.verticalCenter: parent.verticalCenter
                                }

                                StyledText {
                                    text: DankMailService.connected
                                        ? I18n.tr("Connected", "about")
                                        : I18n.tr("Offline", "about")
                                    font.pixelSize: Theme.fontSizeMedium
                                    font.weight: Font.Medium
                                    color: Theme.surfaceText
                                }
                            }
                        }

                        Column {
                            spacing: 2

                            StyledText {
                                text: I18n.tr("Accounts", "about")
                                font.pixelSize: Theme.fontSizeSmall
                                color: Theme.surfaceTextMedium
                            }

                            StyledText {
                                text: String(DankMailService.accounts.length)
                                font.pixelSize: Theme.fontSizeMedium
                                font.weight: Font.Medium
                                color: Theme.surfaceText
                            }
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        visible: aboutPage.hasBuildTime
                        text: I18n.tr("Built: %1", "about").arg(aboutPage.formattedBuildTime)
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    ColumnLayout {
                        Layout.fillWidth: true
                        visible: DankMailService.capabilities.length > 0
                        spacing: Theme.spacingS

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("IPC capabilities", "about")
                            font.pixelSize: Theme.fontSizeSmall
                            color: Theme.surfaceTextMedium
                        }

                        Flow {
                            Layout.fillWidth: true
                            spacing: 6

                            Repeater {
                                model: DankMailService.capabilities

                                Rectangle {
                                    required property var modelData
                                    width: capLabel.implicitWidth + 16
                                    height: 24
                                    radius: 12
                                    color: Theme.withAlpha(Theme.primary, 0.12)

                                    StyledText {
                                        id: capLabel
                                        anchors.centerIn: parent
                                        text: String(modelData)
                                        font.pixelSize: Theme.fontSizeSmall
                                        color: Theme.primary
                                    }
                                }
                            }
                        }
                    }
                }
            }

            // ---- License & credits -------------------------------------
            StyledRect {
                Layout.fillWidth: true
                implicitHeight: licenseSection.implicitHeight + Theme.spacingL * 2
                radius: Theme.cornerRadius
                color: Theme.surfaceContainerHigh
                border.width: 1
                border.color: Theme.outlineLight

                ColumnLayout {
                    id: licenseSection
                    anchors.fill: parent
                    anchors.margins: Theme.spacingL
                    spacing: Theme.spacingM

                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingM

                        DankIcon {
                            name: "gavel"
                            size: Theme.iconSize
                            color: Theme.primary
                        }

                        StyledText {
                            Layout.fillWidth: true
                            text: I18n.tr("License & credits", "about")
                            font.pixelSize: Theme.fontSizeMedium
                            font.weight: Font.DemiBold
                            color: Theme.surfaceText
                        }
                    }

                    StyledText {
                        Layout.fillWidth: true
                        text: I18n.tr("Dux Mail is free software licensed under GPL-3.0-or-later. Parts of the Quickshell UI and widgets are adapted from Dux Calendar (MIT License, Avenge Media LLC). Bundled fonts keep their respective licenses (Inter and Fira Code Nerd Font: OFL; Material Symbols: Apache-2.0).", "about")
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceTextMedium
                        wrapMode: Text.WordWrap
                    }

                    DankButton {
                        text: I18n.tr("View GPL-3.0 license", "about")
                        iconName: "open_in_new"
                        buttonHeight: 34
                        horizontalPadding: Theme.spacingM
                        backgroundColor: Theme.withAlpha(Theme.surfaceText, 0.08)
                        textColor: Theme.surfaceText
                        onClicked: DankMailService.openExternalUrl(aboutPage.licenseUrl)
                    }
                }
            }
        }
    }
}
