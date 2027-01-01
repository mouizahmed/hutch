# The desktop of an environment with desktop = true, run as root in its template:
# XFCE on Xvfb, streamed by Selkies. Hutch's init starts them (guest/desktop.go)
# once the last file here is there. $1 is their page's icon, in base64. Selkies'
# release includes x264 and x265, which are GPL: it's only ever downloaded here,
# never part of an image Hutch publishes.
env=/etc/hutch/desktop
[ ! -e $env ] || exit 0
case "$(uname -m)" in
  x86_64) arch=amd64 sum=8bd577cce6e3f418166fb667789e2b03920c581ec9050a4d1ab48c7ac413ed71 ;;
  aarch64) arch=arm64 sum=cd8a56d581f2975953a24c96269ffca86199bb809a1d11a939e71667221f0ee5 ;;
esac
curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o /tmp/selkies.deb \
  "https://github.com/selkies-project/selkies/releases/download/2.3.2/selkies-2.3.2-$arch.deb"
echo "$sum  /tmp/selkies.deb" | sha256sum -c --quiet
apt-get -o Acquire::Retries=3 update
env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
  xfce4 xfce4-terminal mousepad dbus x11-xserver-utils xdg-utils adwaita-icon-theme \
  xprintidle fonts-dejavu-core libgl1-mesa-dri /tmp/selkies.deb
rm -rf /tmp/selkies.deb /var/lib/apt/lists/*

# The box's Chrome is the browser of the dock and of links.
cat >/usr/local/bin/hutch-browser <<'END'
#!/bin/sh
exec "$(command -v google-chrome || command -v chromium)" \
  --no-first-run --no-default-browser-check --password-store=basic "$@"
END
chmod 755 /usr/local/bin/hutch-browser
mkdir -p /usr/share/applications /usr/share/xfce4/helpers /etc/xdg/xfce4/xfconf/xfce-perchannel-xml
cat >/usr/share/applications/hutch-browser.desktop <<'END'
[Desktop Entry]
Type=Application
Name=Chrome
Exec=hutch-browser %U
Icon=web-browser
Categories=Network;WebBrowser;
MimeType=text/html;x-scheme-handler/http;x-scheme-handler/https;
END
cat >/etc/xdg/mimeapps.list <<'END'
[Default Applications]
text/html=hutch-browser.desktop
x-scheme-handler/http=hutch-browser.desktop
x-scheme-handler/https=hutch-browser.desktop
END
cat >/usr/share/xfce4/helpers/hutch-browser.desktop <<'END'
[Desktop Entry]
Type=X-XFCE-Helper
Name=Chrome
Icon=web-browser
X-XFCE-Category=WebBrowser
X-XFCE-Binaries=hutch-browser;
X-XFCE-Commands=%B;
X-XFCE-CommandsWithParameter=%B "%s";
END
helpers=/etc/xdg/xfce4/helpers.rc
touch $helpers
sed -i '/^WebBrowser=/d' $helpers
echo WebBrowser=hutch-browser >>$helpers
cat >/etc/xdg/xfce4/xfconf/xfce-perchannel-xml/xfwm4.xml <<'END'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfwm4" version="1.0">
  <property name="general" type="empty">
    <property name="workspace_count" type="int" value="1"/>
    <property name="scroll_workspaces" type="bool" value="false"/>
  </property>
</channel>
END

mkdir -p /etc/hutch
echo "$1" | base64 -d >/etc/hutch/icon.png
cat >$env <<'END'
DISPLAY=:1
DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus
AGENT_BROWSER_HEADED=true
END
kill -HUP 1
