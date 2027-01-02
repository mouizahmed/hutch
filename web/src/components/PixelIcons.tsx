import arrowLeft from "pixelarticons/svg/arrow-left.svg?raw";
import box from "pixelarticons/svg/box.svg?raw";
import camera from "pixelarticons/svg/camera-sharp.svg?raw";
import check from "pixelarticons/svg/check.svg?raw";
import chevronDown from "pixelarticons/svg/chevron-down.svg?raw";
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
import logOut from "pixelarticons/svg/logout.svg?raw";
import menu from "pixelarticons/svg/menu.svg?raw";
import minus from "pixelarticons/svg/minus.svg?raw";
import more from "pixelarticons/svg/more-horizontal-sharp.svg?raw";
import monitor from "pixelarticons/svg/monitor-sharp.svg?raw";
import moon from "pixelarticons/svg/moon.svg?raw";
import pencil from "pixelarticons/svg/pen-square.svg?raw";
import pause from "pixelarticons/svg/pause.svg?raw";
import play from "pixelarticons/svg/play.svg?raw";
import plug from "pixelarticons/svg/plug.svg?raw";
import plus from "pixelarticons/svg/plus.svg?raw";
import refresh from "pixelarticons/svg/refresh-sharp.svg?raw";
import robot from "pixelarticons/svg/robot.svg?raw";
import search from "pixelarticons/svg/search.svg?raw";
import send from "pixelarticons/svg/send.svg?raw";
import server from "pixelarticons/svg/server-sharp.svg?raw";
import shield from "pixelarticons/svg/shield-sharp.svg?raw";
import signal from "pixelarticons/svg/signal.svg?raw";
import sliders from "pixelarticons/svg/sliders-horizontal.svg?raw";
import sparkles from "pixelarticons/svg/sparkles.svg?raw";
import star from "pixelarticons/svg/star.svg?raw";
import stop from "pixelarticons/svg/stop.svg?raw";
import sun from "pixelarticons/svg/sun.svg?raw";
import terminal from "pixelarticons/svg/terminal-sharp.svg?raw";
import tools from "pixelarticons/svg/tools.svg?raw";
import download from "pixelarticons/svg/download-sharp.svg?raw";
import upload from "pixelarticons/svg/upload-sharp.svg?raw";
import attachment from "pixelarticons/svg/attachment-sharp.svg?raw";
import file from "pixelarticons/svg/file-sharp.svg?raw";
import undo from "pixelarticons/svg/undo-sharp.svg?raw";
import arrowDown from "pixelarticons/svg/arrow-down.svg?raw";
import arrowUp from "pixelarticons/svg/arrow-up.svg?raw";
import archive from "pixelarticons/svg/archive-sharp.svg?raw";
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
  return function PixelIcon({ className = "h-5 w-5" }: { className?: string | undefined }) {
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
export const PixelChevronDown = makePixelIcon(chevronDown);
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
export const PixelMinus = makePixelIcon(minus);
export const PixelDownload = makePixelIcon(download);
export const PixelUpload = makePixelIcon(upload);
export const PixelAttachment = makePixelIcon(attachment);
export const PixelFile = makePixelIcon(file);
export const PixelUndo = makePixelIcon(undo);
export const PixelArrowDown = makePixelIcon(arrowDown);
export const PixelArrowUp = makePixelIcon(arrowUp);
export const PixelArchive = makePixelIcon(archive);
export const PixelMore = makePixelIcon(more);
export const PixelMonitor = makePixelIcon(monitor);
export const PixelMoon = makePixelIcon(moon);
export const PixelPause = makePixelIcon(pause);
export const PixelPlay = makePixelIcon(play);
export const PixelPlug = makePixelIcon(plug);
export const PixelPencil = makePixelIcon(pencil);
export const PixelPlus = makePixelIcon(plus);
export const PixelRefresh = makePixelIcon(refresh);
export const PixelRobot = makePixelIcon(robot);
export const PixelSearch = makePixelIcon(search);
export const PixelSend = makePixelIcon(send);
export const PixelServer = makePixelIcon(server);
export const PixelShield = makePixelIcon(shield);
export const PixelSignal = makePixelIcon(signal);
export const PixelSliders = makePixelIcon(sliders);
const PixelSparkles = makePixelIcon(sparkles);
export const PixelStar = makePixelIcon(star);
// pixelarticons has only the outlined star; this fills the same outline.
export const PixelStarFilled = makePixelIcon(
  '<svg><path d="M11 1H13V3H15V7H23V11H21V13H19V16H21V22H16V20H14V18H10V20H8V22H3V16H5V13H3V11H1V7H9V3H11Z"/></svg>',
);
export const PixelStop = makePixelIcon(stop);
export const PixelSun = makePixelIcon(sun);
export const PixelTerminal = makePixelIcon(terminal);
export const PixelTools = makePixelIcon(tools);
export const PixelTrash = makePixelIcon(trash);
export const PixelWarning = makePixelIcon(warning);

// Brand pixel icons (24x24 integer pixel grid):
// - Anthropic, OpenAI, GitHub from hackernoon/pixel-icon-library (MIT)
// - OpenCode, pi, Antigravity custom pixel marks matching the same 24x24 grid
// - Claude Code, Codex, Gemini, DeepSeek, OpenRouter, Vercel: each logo drawn onto the
//   24x24 grid and kept where at least a third to a half of a pixel is covered
const anthropicBrand = `<svg viewBox="0 0 24 24"><path d="M16,17V15H15V12H14V10H13V8H12V6H11V4H7V6H6V8H5v2H4v2H3v3H2v2H1v2H4V17H5V15h8v2h1v2h3V17Zm-5-5H7V10H8V8h2v2h1Z"/><polygon points="23 17 23 19 20 19 20 17 19 17 19 15 18 15 18 13 17 13 17 10 16 10 16 8 15 8 15 6 14 6 14 4 17 4 17 6 18 6 18 8 19 8 19 10 20 10 20 13 21 13 21 15 22 15 22 17 23 17"/></svg>`;
const openAIBrand = `<svg viewBox="0 0 24 24"><path d="M22,8V7H21V6H19V4H18V3H17V2H16V1H11V2H10V3H9V2H6V3H4V4H3V6H2v5H1v5H2v1H3v1H5v2H6v1H7v1H8v1h5V22h1V21h1v1h3V21h2V20h1V18h1V13h1V8ZM9,6h1V4h1V3h5V4h1V5H12V6H11V7H10V9H9v2H8V8H9ZM5,17V16H4V15H3V11H4v2H5v2h8v1H12v1Zm10,1H14v2H13v1H8V20H7V19h5V18h1V17h1V15h1V13h1v3H15Zm5,0H19v1H18v1H16V18h1V16h1V14H17V12H16V11H15v1H14v2H10V13H9v1H7V13H6V12H5V10H4V6H5V5H6V4H8V6H7V8H6v2H7v2H8v1H9V12h1V10h4v1h1V10h2v1h1v1h1v2h1Zm1-5H20V11H19V9H11V8h1V7h7V8h1V9h1Z"/></svg>`;
const openCodeBrand = `<svg viewBox="0 0 24 24"><path d="M16 6H8v12h8V6zm4 16H4V2h16v20z"/></svg>`;
const piBrand = `<svg viewBox="0 0 24 24"><path d="M2 2h15v5H2zM2 7h5v15H2zM12 7h5v5h-5zM7 12h5v5H7zM17 12h5v10h-5z"/></svg>`;
const antigravityBrand = `<svg viewBox="0 0 24 24"><path d="M10 1H14V2H15V3H16V4H17V7H18V10H19V13H20V17H21V19H22V20H23V22H21V21H19V20H18V18H17V16H16V15H15V14H14V13H10V14H9V15H8V16H7V18H6V20H5V21H3V22H1V20H2V19H3V17H4V13H5V10H6V7H7V4H8V3H9V2H10Z"/></svg>`;
const vercelBrand = `<svg viewBox="0 0 24 24"><path d="M11 1h2v1h-2zM10 2h4v1h-4zM10 3h4v1h-4zM9 4h6v1h-6zM9 5h6v1h-6zM8 6h8v1h-8zM8 7h8v1h-8zM7 8h10v1h-10zM6 9h12v1h-12zM6 10h12v1h-12zM5 11h14v1h-14zM5 12h14v1h-14zM4 13h16v1h-16zM4 14h16v1h-16zM3 15h18v1h-18zM2 16h20v1h-20zM2 17h20v1h-20zM1 18h22v1h-22zM1 19h22v1h-22zM0 20h24v1h-24z"/></svg>`;
const openrouterBrand = `<svg viewBox="0 0 24 24"><path d="M5 4h16v1h-16zM3 5h19v1h-19zM2 6h21v1h-21zM2 7h5v1h-5zM10 7h14v1h-14zM1 8h4v1h-4zM12 8h12v1h-12zM0 9h4v1h-4zM13 9h11v1h-11zM0 10h4v1h-4zM13 10h10v1h-10zM0 11h3v1h-3zM13 11h10v1h-10zM0 12h3v1h-3zM14 12h8v1h-8zM0 13h4v1h-4zM13 13h8v1h-8zM0 14h4v1h-4zM13 14h6v1h-6zM1 15h4v1h-4zM12 15h8v1h-8zM1 16h5v1h-5zM11 16h10v1h-10zM2 17h20v1h-20zM3 18h20v1h-20zM4 19h20v1h-20zM6 20h18v1h-18z"/></svg>`;
const deepseekBrand = `<svg viewBox="0 0 24 24"><path d="M11 3h1v1h-1zM16 3h1v1h-1zM4 4h8v1h-8zM16 4h2v1h-2zM3 5h9v1h-9zM16 5h3v1h-3zM21 5h3v1h-3zM2 6h12v1h-12zM16 6h8v1h-8zM1 7h14v1h-14zM17 7h6v1h-6zM0 8h16v1h-16zM18 8h4v1h-4zM0 9h2v1h-2zM4 9h16v1h-16zM0 10h2v1h-2zM7 10h6v1h-6zM14 10h6v1h-6zM0 11h2v1h-2zM8 11h6v1h-6zM15 11h5v1h-5zM0 12h2v1h-2zM9 12h5v1h-5zM16 12h4v1h-4zM0 13h3v1h-3zM10 13h9v1h-9zM1 14h2v1h-2zM11 14h8v1h-8zM1 15h3v1h-3zM11 15h7v1h-7zM2 16h3v1h-3zM8 16h2v1h-2zM12 16h5v1h-5zM2 17h4v1h-4zM8 17h3v1h-3zM13 17h5v1h-5zM3 18h10v1h-10zM14 18h5v1h-5zM5 19h9v1h-9zM7 20h5v1h-5z"/></svg>`;
const geminiBrand = `<svg viewBox="0 0 24 24"><path d="M11 1h2v1h-2zM11 2h2v1h-2zM11 3h2v1h-2zM10 4h4v1h-4zM10 5h4v1h-4zM9 6h6v1h-6zM8 7h8v1h-8zM7 8h10v1h-10zM6 9h12v1h-12zM4 10h16v1h-16zM1 11h22v1h-22zM1 12h22v1h-22zM4 13h16v1h-16zM6 14h12v1h-12zM7 15h10v1h-10zM8 16h8v1h-8zM9 17h6v1h-6zM10 18h4v1h-4zM10 19h4v1h-4zM11 20h2v1h-2zM11 21h2v1h-2zM11 22h2v1h-2z"/></svg>`;
const claudecodeBrand = `<svg viewBox="0 0 24 24"><path d="M3 5h18v1h-18zM3 6h18v1h-18zM3 7h18v1h-18zM3 8h3v1h-3zM7 8h10v1h-10zM18 8h3v1h-3zM3 9h3v1h-3zM7 9h10v1h-10zM18 9h3v1h-3zM3 10h3v1h-3zM7 10h10v1h-10zM18 10h3v1h-3zM0 11h24v1h-24zM0 12h24v1h-24zM0 13h24v1h-24zM3 14h18v1h-18zM3 15h18v1h-18zM3 16h18v1h-18zM4 17h2v1h-2zM7 17h2v1h-2zM15 17h2v1h-2zM18 17h2v1h-2zM4 18h2v1h-2zM7 18h2v1h-2zM15 18h2v1h-2zM18 18h2v1h-2zM4 19h2v1h-2zM7 19h2v1h-2zM15 19h2v1h-2zM18 19h2v1h-2z"/></svg>`;
const codexBrand = `<svg viewBox="0 0 24 24"><path d="M8 0h5v1h-5zM6 1h9v1h-9zM16 1h1v1h-1zM5 2h15v1h-15zM5 3h16v1h-16zM4 4h18v1h-18zM2 5h20v1h-20zM1 6h21v1h-21zM1 7h22v1h-22zM0 8h7v1h-7zM8 8h14v1h-14zM0 9h8v1h-8zM9 9h14v1h-14zM0 10h9v1h-9zM10 10h13v1h-13zM0 11h8v1h-8zM9 11h15v1h-15zM0 12h7v1h-7zM8 12h16v1h-16zM1 13h23v1h-23zM1 14h23v1h-23zM2 15h10v1h-10zM17 15h7v1h-7zM1 16h22v1h-22zM2 17h21v1h-21zM2 18h20v1h-20zM2 19h18v1h-18zM3 20h16v1h-16zM4 21h15v1h-15zM7 22h1v1h-1zM9 22h9v1h-9zM11 23h5v1h-5z"/></svg>`;
const githubBrand = `<svg viewBox="0 0 24 24"><polygon points="23 9 23 15 22 15 22 17 21 17 21 19 20 19 20 20 19 20 19 21 18 21 18 22 16 22 16 23 15 23 15 18 14 18 14 17 15 17 15 16 17 16 17 15 18 15 18 14 19 14 19 9 18 9 18 6 16 6 16 7 15 7 15 8 14 8 14 7 10 7 10 8 9 8 9 7 8 7 8 6 6 6 6 9 5 9 5 14 6 14 6 15 7 15 7 16 9 16 9 18 7 18 7 17 6 17 6 16 4 16 4 17 5 17 5 19 6 19 6 20 9 20 9 23 8 23 8 22 6 22 6 21 5 21 5 20 4 20 4 19 3 19 3 17 2 17 2 15 1 15 1 9 2 9 2 7 3 7 3 5 4 5 4 4 5 4 5 3 7 3 7 2 9 2 9 1 15 1 15 2 17 2 17 3 19 3 19 4 20 4 20 5 21 5 21 7 22 7 22 9 23 9"/></svg>`;

const PixelAnthropic = makePixelIcon(anthropicBrand);
const PixelOpenAI = makePixelIcon(openAIBrand);
const PixelOpenCode = makePixelIcon(openCodeBrand);
const PixelPi = makePixelIcon(piBrand);
const PixelAntigravity = makePixelIcon(antigravityBrand);
export const PixelGitHub = makePixelIcon(githubBrand);
const PixelVercel = makePixelIcon(vercelBrand);
const PixelOpenRouter = makePixelIcon(openrouterBrand);
const PixelDeepSeek = makePixelIcon(deepseekBrand);
const PixelGemini = makePixelIcon(geminiBrand);
const PixelClaudeCode = makePixelIcon(claudecodeBrand);
const PixelCodex = makePixelIcon(codexBrand);

export function AgentIcon({ agent, className = "h-5 w-5" }: { agent?: string | undefined; className?: string | undefined }) {
  switch ((agent ?? "").toLowerCase()) {
    case "claude":
      return <PixelClaudeCode className={className} />;
    case "anthropic":
      return <PixelAnthropic className={className} />;
    case "codex":
      return <PixelCodex className={className} />;
    case "openai":
    case "open-ai":
      return <PixelOpenAI className={className} />;
    case "google":
      return <PixelAntigravity className={className} />;
    case "deepseek":
      return <PixelDeepSeek className={className} />;
    case "openrouter":
      return <PixelOpenRouter className={className} />;
    case "vercel":
      return <PixelVercel className={className} />;
    case "opencode":
    case "opencode-go":
      return <PixelOpenCode className={className} />;
    case "pi":
      return <PixelPi className={className} />;
    case "agy":
    case "antigravity":
      return <PixelGemini className={className} />;
    case "gh":
    case "github":
      return <PixelGitHub className={className} />;
    default:
      return <PixelSparkles className={className} />;
  }
}
