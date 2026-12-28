# gh, which Hutch uses for pull requests, and agent-browser (a browser CLI for
# agents) with Chrome for Testing and tuistory (a scripted terminal), so agents
# can see what they build, all pinned. Run as root
# it adds what the image lacks, then run as dev the tools' skills: the image
# needs no sudo. The default image has all of it, so a template built from it
# downloads nothing here.
skills=/usr/local/share/hutch/skills
if [ "$(id -u)" = 0 ]; then
if ! command -v gh >/dev/null; then
  case "$(uname -m)" in
    x86_64) arch=amd64 sum=bb766f710eef8ede859c18578c72c327597cd4c8a85b06001b1f3843c6019386 ;;
    aarch64) arch=arm64 sum=7862c86c72f43df3a2d93ddde6f473285b4e2af61b494849846827e513ef6484 ;;
  esac
  curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o /tmp/gh.tar.gz \
    "https://github.com/cli/cli/releases/download/v2.102.0/gh_2.102.0_linux_$arch.tar.gz"
  echo "$sum  /tmp/gh.tar.gz" | sha256sum -c - >/dev/null
  tar -xzf /tmp/gh.tar.gz -C /tmp
  install -m755 "/tmp/gh_2.102.0_linux_$arch/bin/gh" /usr/local/bin/gh
  rm -rf /tmp/gh.tar.gz "/tmp/gh_2.102.0_linux_$arch"
fi
if command -v npm >/dev/null; then
  # Both tools' READMEs install with npm.
  command -v agent-browser >/dev/null && command -v tuistory >/dev/null ||
    npm install -g --no-fund --no-audit agent-browser@0.45.0 tuistory@0.12.0
else
  echo "agent-browser, tuistory: skipped, the image has no npm"
fi
# Chrome for Testing has no Linux arm64 build. Its libraries are the ones
# agent-browser install --with-deps installs (cli/src/install.rs), by their t64
# names where the release renamed them.
if [ "$(uname -m)" = x86_64 ] && ! command -v google-chrome >/dev/null && ! command -v chromium >/dev/null; then
  if command -v apt-get >/dev/null; then
    apt-get -o Acquire::Retries=3 update
    pkgs="unzip curl ca-certificates"
    for p in libxcb-shm0 libx11-xcb1 libx11-6 libxcb1 libxext6 libxrandr2 libxcomposite1 libxcursor1 \
      libxdamage1 libxfixes3 libxi6 libgtk-3-0 libpangocairo-1.0-0 libpango-1.0-0 libatk1.0-0 \
      libcairo-gobject2 libcairo2 libgdk-pixbuf-2.0-0 libxrender1 libasound2 libfreetype6 libfontconfig1 \
      libdbus-1-3 libnss3 libnss3-tools libnspr4 libatk-bridge2.0-0 libdrm2 libxkbcommon0 libatspi2.0-0 \
      libcups2 libxshmfence1 libgbm1 fonts-noto-color-emoji fonts-noto-cjk fonts-freefont-ttf; do
      apt-cache show "${p}t64" >/dev/null 2>&1 && p=${p}t64
      pkgs="$pkgs $p"
    done
    env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends $pkgs
    rm -rf /var/lib/apt/lists/*
    curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o /tmp/chrome.zip \
      https://storage.googleapis.com/chrome-for-testing-public/160.0.8195.19/linux64/chrome-linux64.zip
    echo "ba295919382ff9695960754ef033405f1143183b7e2801aeafa73371850e7e88  /tmp/chrome.zip" | sha256sum -c --quiet
    unzip -q /tmp/chrome.zip -d /opt
    rm /tmp/chrome.zip
    ln -sf /opt/chrome-linux64/chrome /usr/local/bin/google-chrome
  else
    echo "Chrome for agent-browser: skipped, the image has no apt-get"
  fi
fi
# Each tool's skill, at its release.
for s in "agent-browser vercel-labs/agent-browser/f0a98351ec920bd826b22c98dacf8414f04b9832" \
  "tuistory remorses/tuistory/7a6acd89c465060559c4b2ecbaf1566e87464f08"; do
  set -- $s
  command -v "$1" >/dev/null && [ ! -e "$skills/$1/SKILL.md" ] || continue
  mkdir -p "$skills/$1"
  curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o "$skills/$1/SKILL.md" "https://raw.githubusercontent.com/$2/skills/$1/SKILL.md"
done
exit 0
fi
# The skills for Claude Code (whose skills OpenCode reads too) and Codex, unless
# one of that name is there already, as synced from your computer.
for s in agent-browser tuistory; do
  [ -e "$skills/$s/SKILL.md" ] || continue
  for d in ~/.claude/skills ~/.codex/skills; do
    [ -e "$d/$s/SKILL.md" ] && continue
    mkdir -p "$d/$s"
    cp "$skills/$s/SKILL.md" "$d/$s/SKILL.md"
  done
done
