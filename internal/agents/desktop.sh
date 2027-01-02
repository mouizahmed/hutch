# A box's desktop, run as root in its template or in the box itself: XFCE on Xvfb,
# streamed by Selkies. Hutch's init starts them (guest/desktop.go) once the last
# file here is there. $1 is their page's icon, in base64. Selkies' release includes
# x264 and x265, which are GPL: it's only ever downloaded here, never part of an
# image Hutch publishes.
env=/etc/hutch/desktop
fail() { echo "$*" >&2; exit 1; }
start() {
  kill -HUP 1
  for i in $(seq 120); do
    ! curl -fs --noproxy '*' -o /dev/null http://127.0.0.1:6080/ || exit 0
    sleep 0.5
  done
  fail "the desktop is installed but didn't start: see /var/log/hutch/desktop-*.log in the box"
}

# One that was cut off may still be changing packages.
run=/run/hutch/desktop-install
exec 9>$run.lock
flock -w 240 9 || fail "an earlier install of the desktop is still running"
[ ! -e $env ] || start

free=$(df -Pm /var/cache | awk 'NR == 2 { print $4 }')
[ "$free" -ge 500 ] || fail "installing a desktop needs 500 MB of free disk, and this box has $free MB"
if grep -qs ':17C0 0*:0000 0A' /proc/net/tcp /proc/net/tcp6 || grep -qs '/tmp/.X11-unix/X1$' /proc/net/unix; then
  fail "a desktop needs port 6080 and display :1, and something in this box uses one of them: stop it first"
fi

# apt's own files for this are apart, out of the way of another apt-get.
dir=/var/cache/hutch-desktop
rm -rf $dir
trap 'rm -rf $dir' EXIT
mkdir -p $dir/lists
case "$(uname -m)" in
  x86_64) arch=amd64 sum=8bd577cce6e3f418166fb667789e2b03920c581ec9050a4d1ab48c7ac413ed71 ;;
  aarch64) arch=arm64 sum=cd8a56d581f2975953a24c96269ffca86199bb809a1d11a939e71667221f0ee5 ;;
esac
curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o $dir/selkies.deb \
  "https://github.com/selkies-project/selkies/releases/download/2.3.2/selkies-2.3.2-$arch.deb"
echo "$sum  $dir/selkies.deb" | sha256sum -c --quiet
apt="env DEBIAN_FRONTEND=noninteractive apt-get -y -o Acquire::Retries=3 -o DPkg::Lock::Timeout=240 -o Dir::State::lists=$dir/lists -o Dir::Cache=$dir"
install="$apt install -f --no-install-recommends xfce4 xfce4-terminal mousepad dbus x11-xserver-utils \
xdg-utils adwaita-icon-theme xprintidle fonts-dejavu-core libgl1-mesa-dri $dir/selkies.deb"
# What a power cut left half done, here or in someone else's install.
dpkg --configure -a || true
$apt update
$install --download-only
trap - EXIT
# Cut off halfway, this would leave the box an apt-get that fails: once begun, it
# goes on to its end whatever happens to this script.
rm -f $run.code
(setsid sh -c "{ $install; echo \$? >$run.code; rm -rf $dir; } 9>&-" >$run.log 2>&1 &
  echo $! >$run.pid)
tail -n +1 -f --pid="$(cat $run.pid)" $run.log
[ "$(cat $run.code)" = 0 ]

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
start
