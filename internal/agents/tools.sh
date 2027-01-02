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
    x86_64) arch=amd64 sum=09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e ;;
    aarch64) arch=arm64 sum=46bb1b078dc84ce817b6a14dc1eeb3e1d7c7e6c16f61a84b73ed8a2f4466df02 ;;
  esac
  curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o /tmp/gh.tar.gz \
    "https://github.com/cli/cli/releases/download/v2.108.0/gh_2.108.0_linux_$arch.tar.gz"
  echo "$sum  /tmp/gh.tar.gz" | sha256sum -c - >/dev/null
  tar -xzf /tmp/gh.tar.gz -C /tmp
  install -m755 "/tmp/gh_2.108.0_linux_$arch/bin/gh" /usr/local/bin/gh
  install -Dm644 "/tmp/gh_2.108.0_linux_$arch/LICENSE" /usr/local/share/doc/gh/LICENSE
  rm -rf /tmp/gh.tar.gz "/tmp/gh_2.108.0_linux_$arch"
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
    missing=
    for p in unzip curl ca-certificates libxcb-shm0 libx11-xcb1 libx11-6 libxcb1 libxext6 libxrandr2 libxcomposite1 libxcursor1 \
      libxdamage1 libxfixes3 libxi6 libgtk-3-0 libpangocairo-1.0-0 libpango-1.0-0 libatk1.0-0 \
      libcairo-gobject2 libcairo2 libgdk-pixbuf-2.0-0 libxrender1 libasound2 libfreetype6 libfontconfig1 \
      libdbus-1-3 libnss3 libnss3-tools libnspr4 libatk-bridge2.0-0 libdrm2 libxkbcommon0 libatspi2.0-0 \
      libcups2 libxshmfence1 libgbm1 fonts-noto-color-emoji fonts-noto-cjk fonts-freefont-ttf; do
      dpkg -s "$p" >/dev/null 2>&1 || dpkg -s "${p}t64" >/dev/null 2>&1 || missing="$missing $p"
    done
    if [ -n "$missing" ]; then
      apt-get -o Acquire::Retries=3 update
      pkgs=
      for p in $missing; do
        apt-cache show "${p}t64" >/dev/null 2>&1 && p=${p}t64
        pkgs="$pkgs $p"
      done
      env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends $pkgs
      rm -rf /var/lib/apt/lists/*
    fi
    if [ -z "$SKIP_CHROME" ]; then
      curl -fsSL --speed-limit 1000 --speed-time 60 --retry 5 --retry-all-errors -o /tmp/chrome.zip \
        https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.112/linux64/chrome-linux64.zip
      echo "6b10f4a9d82f26bff4c2ad4884f3ff955245de7cd8c9ec0745eee485fdd2f4eb  /tmp/chrome.zip" | sha256sum -c --quiet
      unzip -q /tmp/chrome.zip -d /opt
      rm /tmp/chrome.zip
      ln -sf /opt/chrome-linux64/chrome /usr/local/bin/google-chrome
    fi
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
for s in agent-browser tuistory desktop; do
  [ -e "$skills/$s/SKILL.md" ] || continue
  for d in ~/.claude/skills ~/.codex/skills; do
    [ -e "$d/$s/SKILL.md" ] && continue
    mkdir -p "$d/$s"
    cp "$skills/$s/SKILL.md" "$d/$s/SKILL.md"
  done
done
