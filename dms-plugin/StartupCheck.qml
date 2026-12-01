import QtQuick
import qs.Common

QtObject {
    function check(done) {
        Proc.runCommand(
            "duxmail.depCheck",
            ["sh", "-c", "[ -x \"$HOME/.local/bin/dmail\" ] || command -v dmail >/dev/null 2>&1"],
            (stdout, exitCode) => {
                if (exitCode === 0) {
                    done(null);
                    return;
                }
                done({
                    "title": I18n.trFor("dankmailUnread", "Dux Mail (dmail) is required"),
                    "details": I18n.trFor("dankmailUnread", "This plugin needs the Dux Mail desktop app (dmail daemon). Install via AUR (paru -S dux-mail) or from source (github.com/arqueon/dux-mail), enable the daemon (systemctl --user enable --now dmail), and re-enable this plugin. Runtime dependencies: quickshell, xdg-utils, optional gnome-keyring (source builds also need go and git).")
                });
            }
        );
    }
}
