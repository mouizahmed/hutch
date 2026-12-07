import arrowLeft from "pixelarticons/svg/arrow-left.svg?raw";
import box from "pixelarticons/svg/box.svg?raw";
import camera from "pixelarticons/svg/camera-sharp.svg?raw";
import check from "pixelarticons/svg/check.svg?raw";
import chevronRight from "pixelarticons/svg/chevron-right.svg?raw";
import close from "pixelarticons/svg/close.svg?raw";
import collapse from "pixelarticons/svg/collapse.svg?raw";
import copy from "pixelarticons/svg/copy-sharp.svg?raw";
import expand from "pixelarticons/svg/expand.svg?raw";
import externalLink from "pixelarticons/svg/external-link-sharp.svg?raw";
import fileDiff from "pixelarticons/svg/file-text-sharp.svg?raw";
import folder from "pixelarticons/svg/folder-sharp.svg?raw";
import gitFork from "pixelarticons/svg/git-branch-sharp.svg?raw";
import globe from "pixelarticons/svg/globe.svg?raw";
import keyRound from "pixelarticons/svg/key.svg?raw";
import keyboard from "pixelarticons/svg/keyboard-sharp.svg?raw";
import list from "pixelarticons/svg/list-box-sharp.svg?raw";
import lock from "pixelarticons/svg/lock-sharp.svg?raw";
import logOut from "pixelarticons/svg/logout-sharp.svg?raw";
import menu from "pixelarticons/svg/menu.svg?raw";
import moon from "pixelarticons/svg/moon.svg?raw";
import pause from "pixelarticons/svg/pause.svg?raw";
import play from "pixelarticons/svg/play.svg?raw";
import plug from "pixelarticons/svg/plug.svg?raw";
import plus from "pixelarticons/svg/plus.svg?raw";
import refresh from "pixelarticons/svg/refresh-sharp.svg?raw";
import search from "pixelarticons/svg/search.svg?raw";
import send from "pixelarticons/svg/send.svg?raw";
import server from "pixelarticons/svg/server-sharp.svg?raw";
import shield from "pixelarticons/svg/shield-sharp.svg?raw";
import signal from "pixelarticons/svg/signal.svg?raw";
import sliders from "pixelarticons/svg/sliders-horizontal.svg?raw";
import sparkles from "pixelarticons/svg/sparkles.svg?raw";
import stop from "pixelarticons/svg/stop.svg?raw";
import sun from "pixelarticons/svg/sun.svg?raw";
import terminal from "pixelarticons/svg/terminal-sharp.svg?raw";
import trash from "pixelarticons/svg/trash-sharp.svg?raw";
import warning from "pixelarticons/svg/warning-diamond.svg?raw";

function extractInner(svg: string): string {
  const start = svg.indexOf(">");
  const end = svg.lastIndexOf("</svg>");
  if (start === -1 || end === -1) return "";
  return svg.slice(start + 1, end);
}

function makePixelIcon(raw: string) {
  const inner = extractInner(raw);
  return function PixelIcon({ className = "h-4 w-4" }: { className?: string }) {
    return (
      <svg
        viewBox="0 0 24 24"
        fill="currentColor"
        aria-hidden="true"
        className={`shrink-0 ${className}`}
        dangerouslySetInnerHTML={{ __html: inner }}
      />
    );
  };
}

export const PixelArrowLeft = makePixelIcon(arrowLeft);
export const PixelBox = makePixelIcon(box);
export const PixelCamera = makePixelIcon(camera);
export const PixelCheck = makePixelIcon(check);
export const PixelChevronRight = makePixelIcon(chevronRight);
export const PixelClose = makePixelIcon(close);
export const PixelCollapse = makePixelIcon(collapse);
export const PixelCopy = makePixelIcon(copy);
export const PixelExpand = makePixelIcon(expand);
export const PixelExternalLink = makePixelIcon(externalLink);
export const PixelFileDiff = makePixelIcon(fileDiff);
export const PixelFolder = makePixelIcon(folder);
export const PixelGitFork = makePixelIcon(gitFork);
export const PixelGlobe = makePixelIcon(globe);
export const PixelKey = makePixelIcon(keyRound);
export const PixelKeyboard = makePixelIcon(keyboard);
export const PixelList = makePixelIcon(list);
export const PixelLock = makePixelIcon(lock);
export const PixelLogOut = makePixelIcon(logOut);
export const PixelMenu = makePixelIcon(menu);
export const PixelMoon = makePixelIcon(moon);
export const PixelPause = makePixelIcon(pause);
export const PixelPlay = makePixelIcon(play);
export const PixelPlug = makePixelIcon(plug);
export const PixelPlus = makePixelIcon(plus);
export const PixelRefresh = makePixelIcon(refresh);
export const PixelSearch = makePixelIcon(search);
export const PixelSend = makePixelIcon(send);
export const PixelServer = makePixelIcon(server);
export const PixelShield = makePixelIcon(shield);
export const PixelSignal = makePixelIcon(signal);
export const PixelSliders = makePixelIcon(sliders);
export const PixelSparkles = makePixelIcon(sparkles);
export const PixelStop = makePixelIcon(stop);
export const PixelSun = makePixelIcon(sun);
export const PixelTerminal = makePixelIcon(terminal);
export const PixelTrash = makePixelIcon(trash);
export const PixelWarning = makePixelIcon(warning);
