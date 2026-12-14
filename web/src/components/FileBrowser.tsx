import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  PixelArrowLeft as ArrowLeft,
  PixelChevronRight as ChevronRight,
  PixelClose as X,
  PixelFileDiff as FileIcon,
  PixelFolder as Folder,
  PixelList as ListIcon,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelTrash as Trash2,
} from "./PixelIcons";
import { ModalFrame } from "./Modals";
import { copyText } from "../lib/clipboard";
import { api, APIError, type Box, type WorkspaceEntry, type WorkspaceFile, errText } from "../lib/api";
import { Loading, Spinner } from "./Loading";

interface DirState {
  entries: WorkspaceEntry[];
  loading: boolean;
  error: string | null;
  truncated?: boolean | undefined;
}

interface OpenFile {
  path: string;
  loading: boolean;
  error: string | null;
  meta?: WorkspaceFile | undefined;
  /** What the box had when it was read, newlines normalized for the textarea. */
  original: string;
  buffer: string;
  crlf: boolean;
  revision?: string | undefined;
  conflict?: { current?: string | undefined; deleted?: boolean | undefined } | undefined;
  saving?: boolean | undefined;
}

// Dirty buffers survive leaving the page (and coming back) for the life of the tab.
const openFilesCache = new Map<string, { files: OpenFile[]; active: string | null }>();

// What the server accepts in one raw upload.
const maxUploadBytes = 32 * 1024 * 1024;

function parentOf(p: string): string {
  const i = p.lastIndexOf("/");
  return i < 0 ? "" : p.slice(0, i);
}

function baseName(p: string): string {
  const i = p.lastIndexOf("/");
  return i < 0 ? p : p.slice(i + 1);
}

function joinPath(dir: string, name: string): string {
  return dir ? `${dir}/${name}` : name;
}

function fmtSize(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

function isDirLike(e: WorkspaceEntry): boolean {
  return e.type === "dir" || (e.type === "symlink" && e.target === "dir");
}


function fromBox(content: string): { text: string; crlf: boolean } {
  const crlf = content.includes("\r\n");
  return { text: crlf ? content.replace(/\r\n/g, "\n") : content, crlf };
}

function toBox(text: string, crlf: boolean): string {
  return crlf ? text.replace(/\r?\n/g, "\r\n") : text;
}

export function FileBrowser({
  box,
  onBack,
  onWake,
  onNotify,
}: {
  box: Box;
  onBack: () => void;
  onWake: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const isRunning = box.state === "running";
  const cached = openFilesCache.get(box.id);
  const [dirs, setDirs] = useState<Record<string, DirState | undefined>>({});
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set([""]));
  const [selectedDir, setSelectedDir] = useState("");
  const [files, setFiles] = useState<OpenFile[]>(cached?.files ?? []);
  const [active, setActive] = useState<string | null>(cached?.active ?? null);
  const [treeOpen, setTreeOpen] = useState(() => window.innerWidth > 860 || !cached?.active);
  const [dialog, setDialog] = useState<
    | { kind: "new-file" | "new-folder"; dir: string }
    | { kind: "rename"; entry: WorkspaceEntry }
    | null
  >(null);
  const [waking, setWaking] = useState(false);
  const [dropping, setDropping] = useState(false);
  const uploadInput = useRef<HTMLInputElement>(null);

  useEffect(() => {
    openFilesCache.set(box.id, { files, active });
  }, [box.id, files, active]);

  const dirty = files.some((f) => f.buffer !== f.original);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => {
      e.preventDefault();
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  const loadDir = useCallback(
    async (path: string) => {
      setDirs((prev) => ({ ...prev, [path]: { entries: prev[path]?.entries ?? [], loading: true, error: null } }));
      try {
        const l = await api.listWorkspace(box.id, path);
        setDirs((prev) => ({ ...prev, [path]: { entries: l.entries, loading: false, error: null, truncated: l.truncated } }));
      } catch (err) {
        setDirs((prev) => ({
          ...prev,
          [path]: { entries: prev[path]?.entries ?? [], loading: false, error: errText(err, "Failed to list") },
        }));
      }
    },
    [box.id],
  );

  useEffect(() => {
    if (isRunning) void loadDir("");
  }, [isRunning, loadDir]);

  const updateFile = (path: string, patch: Partial<OpenFile> | ((f: OpenFile) => Partial<OpenFile>)) => {
    setFiles((prev) => prev.map((f) => (f.path === path ? { ...f, ...(typeof patch === "function" ? patch(f) : patch) } : f)));
  };

  const readInto = useCallback(
    async (path: string, keepBuffer: boolean) => {
      try {
        const meta = await api.readWorkspaceFile(box.id, path);
        const { text, crlf } = fromBox(meta.content);
        setFiles((prev) =>
          prev.map((f) =>
            f.path === path
              ? {
                  ...f,
                  loading: false,
                  error: null,
                  meta,
                  original: text,
                  buffer: keepBuffer ? f.buffer : text,
                  crlf,
                  revision: meta.revision,
                  conflict: undefined,
                }
              : f,
          ),
        );
      } catch (err) {
        updateFile(path, { loading: false, error: errText(err, "Failed to read") });
      }
    },
    [box.id],
  );

  const openFile = (path: string) => {
    setActive(path);
    if (window.innerWidth <= 860) setTreeOpen(false);
    if (files.some((f) => f.path === path)) return;
    setFiles((prev) => [...prev, { path, loading: true, error: null, original: "", buffer: "", crlf: false }]);
    void readInto(path, false);
  };

  const closeFile = (path: string) => {
    const f = files.find((x) => x.path === path);
    if (f && f.buffer !== f.original && !window.confirm(`Discard unsaved changes to ${path}?`)) return;
    const rest = files.filter((x) => x.path !== path);
    setFiles(rest);
    if (active === path) setActive(rest[rest.length - 1]?.path ?? null);
  };

  const save = async (path: string, overwrite = false) => {
    const f = files.find((x) => x.path === path);
    if (!f || f.saving || f.meta?.binary || f.meta?.too_large) return;
    updateFile(path, { saving: true });
    try {
      const res = await api.writeWorkspaceFile(box.id, {
        path,
        content: toBox(f.buffer, f.crlf),
        base_revision: f.revision,
        overwrite,
      });
      updateFile(path, (cur) => ({ saving: false, original: f.buffer, revision: res.revision, conflict: undefined, error: cur.error }));
      onNotify(`Saved ${path}`);
      void loadDir(parentOf(path));
    } catch (err) {
      if (err instanceof APIError && err.status === 409) {
        let current: string | undefined;
        try {
          current = (await api.readWorkspaceFile(box.id, path)).revision;
        } catch {
          // Deleted since it was opened.
        }
        updateFile(path, { saving: false, conflict: { current, deleted: current === undefined } });
      } else {
        updateFile(path, { saving: false });
        onNotify(errText(err, "Save failed"));
      }
    }
  };

  const toggleDir = (path: string) => {
    setSelectedDir(path);
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(path)) {
        next.delete(path);
      } else {
        next.add(path);
        if (!dirs[path]) void loadDir(path);
      }
      return next;
    });
  };

  const removeEntry = async (e: WorkspaceEntry) => {
    const folder = e.type === "dir";
    const msg = folder
      ? `Delete the folder ${e.path} and everything in it from ${box.id}? This can't be undone.`
      : `Delete ${e.path} from ${box.id}? This can't be undone.`;
    if (!window.confirm(msg)) return;
    const open = files.find((f) => f.path === e.path);
    try {
      await api.deleteWorkspaceEntry(box.id, e.path, { recursive: folder, baseRevision: open?.revision });
      setFiles((prev) => prev.filter((f) => f.path !== e.path && !f.path.startsWith(`${e.path}/`)));
      if (active === e.path || active?.startsWith(`${e.path}/`)) setActive(null);
      onNotify(`Deleted ${e.path}`);
    } catch (err) {
      onNotify(errText(err, "Delete failed"));
    }
    void loadDir(parentOf(e.path));
  };

  // Files go in as raw bytes, into the selected folder. One that exists is
  // replaced only after a confirmation.
  const uploadFiles = async (list: File[], dir: string) => {
    for (const f of list) {
      const p = joinPath(dir, f.name);
      try {
        if (f.size > maxUploadBytes) throw new Error(`${f.name} is over ${fmtSize(maxUploadBytes)}; use hutch cp`);
        try {
          await api.uploadWorkspaceFile(box.id, p, f);
        } catch (err) {
          if (!(err instanceof APIError && err.status === 409)) throw err;
          if (!window.confirm(`${p} already exists in ${box.id}. Replace it?`)) continue;
          await api.uploadWorkspaceFile(box.id, p, f, true);
        }
        onNotify(`Uploaded ${p}`);
      } catch (err) {
        onNotify(errText(err, `Upload of ${f.name} failed`));
      }
    }
    setExpanded((prev) => new Set(prev).add(dir));
    void loadDir(dir);
  };

  const submitDialog = async (name: string) => {
    if (!dialog) return;
    const clean = name.trim();
    if (!clean || clean.includes("/") || clean === "." || clean === "..") {
      throw new Error("Use a single name without slashes.");
    }
    if (dialog.kind === "rename") {
      const from = dialog.entry.path;
      const to = joinPath(parentOf(from), clean);
      const open = files.find((f) => f.path === from);
      if (open && open.buffer !== open.original) throw new Error("Save or close the open file first.");
      await api.renameWorkspace(box.id, from, to);
      setFiles((prev) => prev.map((f) => (f.path === from ? { ...f, path: to } : f)));
      if (active === from) setActive(to);
      void loadDir(parentOf(from));
      onNotify(`Renamed to ${to}`);
    } else if (dialog.kind === "new-folder") {
      const p = joinPath(dialog.dir, clean);
      await api.mkdirWorkspace(box.id, p);
      setExpanded((prev) => new Set(prev).add(dialog.dir));
      void loadDir(dialog.dir);
    } else {
      const p = joinPath(dialog.dir, clean);
      const res = await api.writeWorkspaceFile(box.id, { path: p, content: "" });
      setExpanded((prev) => new Set(prev).add(dialog.dir));
      void loadDir(dialog.dir);
      setFiles((prev) => [...prev, { path: p, loading: false, error: null, original: "", buffer: "", crlf: false, revision: res.revision, meta: { path: p, size: 0, content: "" } }]);
      setActive(p);
    }
    setDialog(null);
  };

  // Live refresh, as on the Git page: while the tab is visible and the page was
  // used in the last ten minutes, check the open file's revision every few
  // seconds. An agent's change loads in place when there are no unsaved edits;
  // with unsaved edits, the conflict shows at once instead of at the next save.
  // The same tick re-lists the folders open in the tree.
  const filesRef = useRef(files);
  filesRef.current = files;
  const activeRef = useRef(active);
  activeRef.current = active;
  const dirsRef = useRef(dirs);
  dirsRef.current = dirs;
  const expandedRef = useRef(expanded);
  expandedRef.current = expanded;
  const treeOpenRef = useRef(treeOpen);
  treeOpenRef.current = treeOpen;
  const lastUse = useRef(Date.now());
  const [live, setLive] = useState(true);
  const [updated, setUpdated] = useState<string | null>(null);
  useEffect(() => {
    const touch = () => {
      lastUse.current = Date.now();
    };
    window.addEventListener("pointerdown", touch);
    window.addEventListener("keydown", touch);
    window.addEventListener("scroll", touch, true);
    return () => {
      window.removeEventListener("pointerdown", touch);
      window.removeEventListener("keydown", touch);
      window.removeEventListener("scroll", touch, true);
    };
  }, []);
  useEffect(() => {
    if (!updated) return;
    const t = window.setTimeout(() => setUpdated(null), 4000);
    return () => window.clearTimeout(t);
  }, [updated]);
  useEffect(() => {
    if (!isRunning) return;
    let polling = false;
    let unsupported = false;
    let listing = false;
    // The tree: re-list each folder on screen (expanded, under expanded
    // parents) without a loading state, and touch state only when a listing
    // changed, so an agent's new, deleted or resized files show up.
    const shownDirs = () => {
      const exp = expandedRef.current;
      const shown = (p: string): boolean => p === "" || (exp.has(p) && shown(parentOf(p)));
      return [...exp].filter((p) => shown(p) && dirsRef.current[p] && !dirsRef.current[p].loading).slice(0, 24);
    };
    const treeTick = async () => {
      // On a phone the tree is hidden while the editor is open.
      if (listing || (!treeOpenRef.current && window.innerWidth < 768)) return;
      listing = true;
      try {
        const paths = shownDirs();
        const got = await Promise.allSettled(paths.map((p) => api.listWorkspace(box.id, p)));
        setDirs((prev) => {
          let next = prev;
          got.forEach((r, i) => {
            const p = paths[i];
            const cur = p === undefined ? undefined : prev[p];
            // Gone (its parent's listing drops it), or reloaded by hand meanwhile.
            if (p === undefined || r.status !== "fulfilled" || !cur || cur.loading) return;
            const l = r.value;
            if (!cur.error && !!cur.truncated === !!l.truncated && JSON.stringify(cur.entries) === JSON.stringify(l.entries)) return;
            if (next === prev) next = { ...prev };
            next[p] = { entries: l.entries, loading: false, error: null, truncated: l.truncated };
          });
          return next;
        });
      } finally {
        listing = false;
      }
    };
    const watchable = (f: OpenFile | undefined): f is OpenFile =>
      !!f && !f.loading && !f.saving && !f.error && !!f.revision && !f.meta?.binary && !f.meta?.too_large;
    const tick = async () => {
      const fresh = Date.now() - lastUse.current < 10 * 60 * 1000;
      setLive(fresh);
      if (!fresh || document.visibilityState !== "visible") return;
      void treeTick();
      if (polling || unsupported) return;
      const path = activeRef.current;
      const start = filesRef.current.find((x) => x.path === path);
      if (!path || !watchable(start)) return;
      const asked = start.revision;
      polling = true;
      try {
        let st: { revision?: string | undefined; too_large?: boolean | undefined } | null;
        try {
          st = await api.statWorkspaceFile(box.id, path);
        } catch (err) {
          if (!(err instanceof APIError)) return;
          if (err.status === 501) unsupported = true; // no sha256sum in this box
          if (err.status !== 404) return;
          st = null; // deleted
        }
        const cur = filesRef.current.find((x) => x.path === path);
        // A save, reload or switch happened meanwhile: this answer is stale.
        if (!watchable(cur) || cur.revision !== asked) return;
        if (st === null) {
          if (!cur.conflict?.deleted) updateFile(path, { conflict: { deleted: true } });
          return;
        }
        if (!st.too_large && st.revision === cur.revision) {
          // Back to what was opened (an agent undid its change, say).
          if (cur.conflict) updateFile(path, { conflict: undefined });
          return;
        }
        if (cur.buffer !== cur.original) {
          if (cur.conflict?.current !== st.revision || cur.conflict?.deleted) {
            updateFile(path, { conflict: { current: st.revision } });
          }
          return;
        }
        const meta = await api.readWorkspaceFile(box.id, path);
        const { text, crlf } = fromBox(meta.content);
        let loaded = false as boolean;
        setFiles((prev) =>
          prev.map((f) => {
            if (f.path !== path || f.revision !== asked) return f;
            if (f.buffer !== f.original) {
              // Typing started while it was read: keep it, and say it changed.
              return { ...f, conflict: { current: meta.revision } };
            }
            loaded = true;
            return { ...f, meta, original: text, buffer: text, crlf, revision: meta.revision, conflict: undefined, error: null };
          }),
        );
        if (loaded) setUpdated(path);
      } catch {
        // Best effort; the next tick tries again.
      } finally {
        polling = false;
      }
    };
    const timer = window.setInterval(() => void tick(), 4000);
    const onVis = () => {
      if (document.visibilityState === "visible") void tick();
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, [isRunning, box.id]);

  const activeFile = files.find((f) => f.path === active) ?? null;

  if (!isRunning) {
    return (
      <div className="w-full">
        <Header box={box} onBack={onBack} />
        <div className="rounded-[2px] border border-line-2 bg-sleep-bg p-8 text-center">
          <div className="text-[13px] font-medium text-ink">
            {box.id} is {box.state}
          </div>
          <p className="mx-auto mt-1.5 max-w-md text-[12.5px] text-ink-2">
            Files are read from the running box. Opening this page doesn't wake it.
            {files.length > 0 && ` ${files.length} open file(s) are kept here until you come back.`}
          </p>
          <button
            type="button"
            disabled={waking}
            onClick={() => void (async () => {
              setWaking(true);
              try {
                await onWake();
              } finally {
                setWaking(false);
              }
            })()}
            className="mt-4 inline-flex h-11 items-center gap-2 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-50"
          >
            {waking ? <Spinner className="text-current" /> : <Play className="h-3.5 w-3.5" />}
            {waking ? "Waking..." : "Wake to open files"}
          </button>
        </div>
      </div>
    );
  }

  return (
    <div className="flex h-[calc(100dvh-120px)] min-h-[420px] w-full flex-col">
      <Header box={box} onBack={onBack}>
        <button
          type="button"
          onClick={() => setTreeOpen((v) => !v)}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:bg-surface-2 md:hidden"
        >
          <ListIcon className="h-4 w-4" />
          {treeOpen ? "Editor" : "Files"}
        </button>
      </Header>
      <div className="flex min-h-0 flex-1 overflow-hidden rounded-[2px] border border-line bg-surface">
        {/* Tree */}
        <div
          onDragOver={(e) => {
            if (!e.dataTransfer.types.includes("Files")) return;
            e.preventDefault();
            setDropping(true);
          }}
          onDragLeave={(e) => {
            if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDropping(false);
          }}
          onDrop={(e) => {
            if (!e.dataTransfer.types.includes("Files")) return;
            e.preventDefault();
            setDropping(false);
            void uploadFiles(Array.from(e.dataTransfer.files), selectedDir);
          }}
          className={`${treeOpen ? "flex" : "hidden"} w-full min-w-0 flex-col border-r border-line md:flex md:w-[300px] md:shrink-0 ${
            dropping ? "bg-accent-bg" : ""
          }`}
        >
          <div className="flex items-center justify-between gap-1 border-b border-line px-3 py-2">
            <span className="truncate font-mono text-[11.5px] text-ink-3">/workspace/{selectedDir}</span>
            <div className="flex shrink-0 items-center gap-0.5">
              <IconBtn title="New file" onClick={() => setDialog({ kind: "new-file", dir: selectedDir })}>
                <Plus className="h-4 w-4" />
              </IconBtn>
              <IconBtn title="New folder" onClick={() => setDialog({ kind: "new-folder", dir: selectedDir })}>
                <Folder className="h-4 w-4" />
              </IconBtn>
              <input
                ref={uploadInput}
                type="file"
                multiple
                hidden
                onChange={(e) => {
                  void uploadFiles(Array.from(e.target.files ?? []), selectedDir);
                  e.target.value = "";
                }}
              />
              <button
                type="button"
                title={`Upload files to /workspace/${selectedDir} (or drop them here)`}
                onClick={() => uploadInput.current?.click()}
                className="inline-flex h-7 items-center rounded-[2px] px-2 text-[11.5px] text-ink-2 hover:bg-surface-2 hover:text-ink"
              >
                Upload
              </button>
              <IconBtn
                title="Refresh"
                onClick={() => {
                  for (const p of expanded) void loadDir(p);
                }}
              >
                <RefreshCw className="h-4 w-4" />
              </IconBtn>
            </div>
          </div>
          <div className="min-h-0 flex-1 overflow-auto py-1">
            <TreeLevel
              path=""
              depth={0}
              dirs={dirs}
              expanded={expanded}
              active={active}
              selectedDir={selectedDir}
              onToggle={toggleDir}
              onOpen={openFile}
              onRename={(e) => setDialog({ kind: "rename", entry: e })}
              onDelete={(e) => void removeEntry(e)}
              downloadURL={(p) => api.workspaceDownloadURL(box.id, p)}
            />
          </div>
        </div>

        {/* Editor */}
        <div className={`${treeOpen ? "hidden md:flex" : "flex"} min-w-0 flex-1 flex-col`}>
          <div className="flex h-9 shrink-0 items-stretch overflow-x-auto border-b border-line">
            {files.map((f) => {
              const isDirty = f.buffer !== f.original;
              const isActive = f.path === active;
              return (
                <div
                  key={f.path}
                  role="tab"
                  aria-selected={isActive}
                  title={f.path}
                  onClick={() => setActive(f.path)}
                  className={`group relative flex shrink-0 cursor-pointer items-center gap-1.5 border-r border-line pr-1 pl-3 font-mono text-[11.5px] ${
                    isActive
                      ? "bg-accent-bg text-ink after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-accent"
                      : "text-ink-2 hover:bg-surface-2"
                  }`}
                >
                  <span className="max-w-[180px] truncate">{baseName(f.path)}</span>
                  {isDirty && <span className="h-1.5 w-1.5 rounded-full bg-accent" title="Unsaved" />}
                  <button
                    type="button"
                    aria-label={`Close ${f.path}`}
                    onClick={(e) => {
                      e.stopPropagation();
                      closeFile(f.path);
                    }}
                    className="inline-flex h-5 w-5 items-center justify-center rounded-[2px] text-ink-3 hover:bg-surface-3 hover:text-ink"
                  >
                    <X className="h-3 w-3" />
                  </button>
                </div>
              );
            })}
          </div>
          {activeFile ? (
            <EditorPane
              key={activeFile.path}
              file={activeFile}
              boxId={box.id}
              onChange={(buffer) => updateFile(activeFile.path, { buffer })}
              onSave={(overwrite) => void save(activeFile.path, overwrite)}
              onReload={() => {
                updateFile(activeFile.path, { loading: true });
                void readInto(activeFile.path, false);
              }}
              onNotify={onNotify}
              live={live}
              updated={updated === activeFile.path}
            />
          ) : (
            <div className="flex flex-1 items-center justify-center p-6 text-center text-[12.5px] text-ink-3">
              Open a file from <span className="mx-1 font-mono">/workspace</span>. Edits save straight to the box, and a
              save never overwrites a file an agent changed since you opened it.
            </div>
          )}
        </div>
      </div>
      {dialog && (
        <NameDialog
          title={
            dialog.kind === "rename"
              ? `Rename ${dialog.entry.path}`
              : dialog.kind === "new-file"
                ? `New file in /workspace/${dialog.dir}`
                : `New folder in /workspace/${dialog.dir}`
          }
          initial={dialog.kind === "rename" ? dialog.entry.name : ""}
          action={dialog.kind === "rename" ? "Rename" : "Create"}
          onClose={() => setDialog(null)}
          onSubmit={submitDialog}
        />
      )}
    </div>
  );
}

function Header({ box, onBack, children }: { box: Box; onBack: () => void; children?: React.ReactNode | undefined }) {
  return (
    <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
      <div className="flex min-w-0 items-center gap-3">
        <button type="button" onClick={onBack} className="inline-flex items-center gap-1.5 text-[12.5px] text-ink-2 hover:text-ink">
          <ArrowLeft className="h-4 w-4" />
          {box.id}
        </button>
        <span className="text-[14px] font-semibold text-ink">Files</span>
        {box.branch && <span className="truncate font-mono text-[12px] text-ink-3">{box.branch}</span>}
      </div>
      {children}
    </div>
  );
}

function IconBtn({ title, onClick, children }: { title: string; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      type="button"
      title={title}
      aria-label={title}
      onClick={onClick}
      className="inline-flex h-7 w-7 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
    >
      {children}
    </button>
  );
}

function TreeLevel({
  path,
  depth,
  dirs,
  expanded,
  active,
  selectedDir,
  onToggle,
  onOpen,
  onRename,
  onDelete,
  downloadURL,
}: {
  path: string;
  depth: number;
  dirs: Record<string, DirState | undefined>;
  expanded: Set<string>;
  active: string | null;
  selectedDir: string;
  onToggle: (p: string) => void;
  onOpen: (p: string) => void;
  onRename: (e: WorkspaceEntry) => void;
  onDelete: (e: WorkspaceEntry) => void;
  downloadURL: (p: string) => string;
}) {
  const d = dirs[path];
  const pad = { paddingLeft: `${10 + depth * 14}px` };
  if (!d || (d.loading && d.entries.length === 0)) {
    return (
      <div style={pad} className="py-1">
        <Loading inline />
      </div>
    );
  }
  if (d.error) {
    return (
      <div style={pad} className="py-1 pr-2 text-[11.5px] break-words text-err">
        {d.error}
      </div>
    );
  }
  if (d.entries.length === 0) {
    return (
      <div style={pad} className="py-1 text-[11.5px] text-ink-3">
        Empty
      </div>
    );
  }
  return (
    <>
      {d.entries.map((e) => {
        const dirLike = isDirLike(e);
        // .git is the repository's database, not a folder to browse or edit.
        const gitDir = e.name === ".git" && depth === 0;
        const open = expanded.has(e.path);
        const isActive = e.path === active;
        return (
          <div key={e.path}>
            <div
              style={pad}
              className={`group flex h-7 items-center gap-1.5 pr-1.5 text-[12px] ${
                isActive ? "bg-accent-bg text-ink" : selectedDir === e.path ? "bg-surface-2" : "hover:bg-surface-2"
              } ${gitDir ? "opacity-50" : ""}`}
            >
              <button
                type="button"
                disabled={gitDir || (e.type === "symlink" && e.target === "broken") || e.type === "other"}
                onClick={() => (dirLike ? onToggle(e.path) : onOpen(e.path))}
                className="flex min-w-0 flex-1 items-center gap-1.5 text-left disabled:cursor-default"
                title={e.type === "symlink" ? `${e.path} (symlink → ${e.target})` : e.path}
              >
                {dirLike ? (
                  <ChevronRight className={`h-3.5 w-3.5 shrink-0 text-ink-3 transition-transform ${open ? "rotate-90" : ""}`} />
                ) : (
                  <span className="w-3.5 shrink-0" />
                )}
                {dirLike ? <Folder className="h-4 w-4 shrink-0 text-ink-2" /> : <FileIcon className="h-4 w-4 shrink-0 text-ink-3" />}
                <span className={`truncate font-mono ${e.type === "symlink" ? "italic" : ""}`}>{e.name}</span>
              </button>
              {!dirLike && e.type === "file" && <span className="shrink-0 font-mono text-[10.5px] text-ink-3 group-hover:hidden">{fmtSize(e.size)}</span>}
              {!gitDir && (
                <span className="hidden shrink-0 items-center gap-0.5 group-hover:flex group-focus-within:flex">
                  {e.type === "file" && (
                    <a
                      href={downloadURL(e.path)}
                      download={e.name}
                      title="Download"
                      className="inline-flex h-6 items-center rounded-[2px] px-1 font-mono text-[10.5px] text-ink-2 hover:bg-surface-3 hover:text-ink"
                    >
                      ↓
                    </a>
                  )}
                  <button
                    type="button"
                    title="Rename"
                    onClick={() => onRename(e)}
                    className="inline-flex h-6 items-center rounded-[2px] px-1 font-mono text-[10.5px] text-ink-2 hover:bg-surface-3 hover:text-ink"
                  >
                    mv
                  </button>
                  <button
                    type="button"
                    title="Delete"
                    onClick={() => onDelete(e)}
                    className="inline-flex h-6 w-6 items-center justify-center rounded-[2px] text-ink-2 hover:bg-err-bg hover:text-err"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </span>
              )}
            </div>
            {dirLike && open && !gitDir && (
              <TreeLevel
                path={e.path}
                depth={depth + 1}
                dirs={dirs}
                expanded={expanded}
                active={active}
                selectedDir={selectedDir}
                onToggle={onToggle}
                onOpen={onOpen}
                onRename={onRename}
                onDelete={onDelete}
                downloadURL={downloadURL}
              />
            )}
          </div>
        );
      })}
      {d.truncated && (
        <div style={pad} className="py-1 text-[11.5px] text-warn">
          Listing cut short; use a terminal for the rest.
        </div>
      )}
    </>
  );
}

function EditorPane({
  file,
  boxId,
  onChange,
  onSave,
  onReload,
  onNotify,
  live,
  updated,
}: {
  file: OpenFile;
  boxId: string;
  onChange: (buffer: string) => void;
  onSave: (overwrite: boolean) => void;
  onReload: () => void;
  onNotify: (msg: string) => void;
  live: boolean;
  updated: boolean;
}) {
  const taRef = useRef<HTMLTextAreaElement>(null);
  const gutterRef = useRef<HTMLDivElement>(null);
  // Where the cursor and scroll were, so new text from the box keeps them.
  const viewRef = useRef({ start: 0, end: 0, top: 0 });
  const remember = () => {
    const ta = taRef.current;
    if (ta) viewRef.current = { start: ta.selectionStart, end: ta.selectionEnd, top: ta.scrollTop };
  };
  useEffect(() => {
    const onSel = () => {
      if (document.activeElement === taRef.current) remember();
    };
    document.addEventListener("selectionchange", onSel);
    return () => document.removeEventListener("selectionchange", onSel);
  }, []);
  useLayoutEffect(() => {
    const ta = taRef.current;
    if (!ta) return;
    const { start, end, top } = viewRef.current;
    const n = ta.value.length;
    if (document.activeElement === ta) ta.setSelectionRange(Math.min(start, n), Math.min(end, n));
    ta.scrollTop = top;
    if (gutterRef.current) gutterRef.current.scrollTop = ta.scrollTop;
  }, [file.original]);
  const dirty = file.buffer !== file.original;
  const lines = useMemo(() => file.buffer.split("\n").length, [file.buffer]);

  const onKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      if (dirty) onSave(false);
      return;
    }
    if (e.key === "Tab" && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      const ta = e.currentTarget;
      const { selectionStart: s, selectionEnd: end } = ta;
      const next = `${file.buffer.slice(0, s)}\t${file.buffer.slice(end)}`;
      onChange(next);
      requestAnimationFrame(() => {
        ta.selectionStart = ta.selectionEnd = s + 1;
      });
    }
  };

  if (file.loading) {
    return <div className="flex-1 p-5 text-[12.5px] text-ink-3">Reading {file.path}...</div>;
  }
  if (file.error) {
    return (
      <div className="flex-1 p-5">
        <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">{file.error}</div>
        <button type="button" onClick={onReload} className="mt-3 text-[12px] text-ink hover:underline">
          Try again
        </button>
      </div>
    );
  }
  const meta = file.meta;
  if (meta?.binary || meta?.too_large) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
        <div className="font-mono text-[12.5px] text-ink">{file.path}</div>
        <div className="text-[12px] text-ink-2">
          {meta.too_large ? `${fmtSize(meta.size)}; too large to edit in the browser.` : `Binary file, ${fmtSize(meta.size)}.`}
        </div>
        <a
          href={api.workspaceDownloadURL(boxId, file.path)}
          download={baseName(file.path)}
          className="inline-flex h-11 items-center rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:bg-surface-2"
        >
          Download
        </a>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      {file.conflict && (
        <div className="border-b border-warn bg-surface-2 px-4 py-2.5 text-[12px] text-ink">
          <div className="mb-2">
            {file.conflict.deleted
              ? `${file.path} was deleted in the box since you opened it.`
              : `${file.path} changed in the box since you opened it (an agent or a terminal). Your edits are still here.`}
          </div>
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              onClick={() => void copyText(toBox(file.buffer, file.crlf)).then(() => onNotify("Copied your version"))}
              className="h-11 rounded-[2px] border border-line-2 bg-bg px-4 text-[13px] hover:border-line-strong"
            >
              Copy my version
            </button>
            <button
              type="button"
              onClick={() => {
                if (window.confirm("Discard your edits and load the box's version?")) onReload();
              }}
              className="h-11 rounded-[2px] border border-line-2 bg-bg px-4 text-[13px] hover:border-line-strong"
            >
              Load theirs (discard mine)
            </button>
            <button
              type="button"
              onClick={() => {
                if (window.confirm(`Replace ${file.path} in the box with your version?`)) onSave(true);
              }}
              className="h-11 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] text-err"
            >
              Overwrite with mine
            </button>
          </div>
        </div>
      )}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        <div
          ref={gutterRef}
          aria-hidden
          className="hidden w-12 shrink-0 overflow-hidden border-r border-line bg-surface-2 py-3 pr-2 text-right font-mono text-[12px] leading-[20px] text-ink-3 select-none sm:block"
        >
          {Array.from({ length: lines }, (_, i) => (
            <div key={i}>{i + 1}</div>
          ))}
        </div>
        <textarea
          ref={taRef}
          value={file.buffer}
          onChange={(e) => onChange(e.target.value)}
          onKeyDown={onKeyDown}
          onScroll={(e) => {
            if (gutterRef.current) gutterRef.current.scrollTop = e.currentTarget.scrollTop;
            remember();
          }}
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          wrap="off"
          aria-label={`Edit ${file.path}`}
          className="min-h-0 flex-1 resize-none bg-bg p-3 font-mono text-[12px] leading-[20px] text-ink outline-none [tab-size:4]"
        />
      </div>
      <div className="flex items-center justify-between gap-3 border-t border-line px-3.5 py-1.5 font-mono text-[11px] text-ink-3">
        <span className="truncate">
          {file.path} · {lines} lines{file.crlf ? " · CRLF" : ""}
          {meta?.mode ? ` · ${meta.mode}` : ""}
        </span>
        <div className="flex shrink-0 items-center gap-2">
          {updated ? (
            <span className="text-ok">updated from the box</span>
          ) : (
            <span
              title={live ? "Live: changes in the box show up within a few seconds" : "Paused after ten idle minutes; click anywhere to resume"}
              className="inline-flex items-center gap-1"
            >
              <span className={`h-1.5 w-1.5 rounded-full ${live ? "bg-ok-dot" : "bg-ink-3"}`} />
              {live ? "live" : "paused"}
            </span>
          )}
          <a
            href={`/boxes/${encodeURIComponent(boxId)}/git?file=${encodeURIComponent(file.path)}`}
            onClick={(e) => {
              if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
              e.preventDefault();
              window.history.pushState(null, "", e.currentTarget.getAttribute("href") ?? `/boxes/${encodeURIComponent(boxId)}/git`);
              window.dispatchEvent(new PopStateEvent("popstate"));
            }}
            title="Blame and history of this file"
            className="hover:text-ink"
          >
            Git history
          </a>
          <button type="button" onClick={onReload} disabled={dirty} title={dirty ? "Save or discard first" : "Reload from the box"} className="hover:text-ink disabled:opacity-40">
            Reload
          </button>
          {dirty && (
            <button
              type="button"
              onClick={() => {
                if (window.confirm("Discard your unsaved edits?")) onChange(file.original);
              }}
              className="hover:text-ink"
            >
              Discard
            </button>
          )}
          <button
            type="button"
            disabled={!dirty || file.saving || !!file.conflict}
            onClick={() => onSave(false)}
            className="h-6 rounded-[2px] bg-cta px-2.5 font-sans text-[11.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-40"
          >
            {file.saving ? "Saving..." : dirty ? "Save ⌘S" : "Saved"}
          </button>
        </div>
      </div>
    </div>
  );
}

function NameDialog({
  title,
  initial,
  action,
  onClose,
  onSubmit,
}: {
  title: string;
  initial: string;
  action: string;
  onClose: () => void;
  onSubmit: (name: string) => Promise<void>;
}) {
  const [name, setName] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <ModalFrame title={title} onClose={onClose}>
      <form
        onSubmit={(e) => void (async () => {
          e.preventDefault();
          setBusy(true);
          setError(null);
          try {
            await onSubmit(name);
          } catch (err) {
            setError(errText(err, "Failed"));
          } finally {
            setBusy(false);
          }
        })()}
        className="space-y-3"
      >
        {error && <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">{error}</div>}
        <input
          autoFocus
          value={name}
          onChange={(e) => setName(e.target.value)}
          className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
        />
        <div className="flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={busy || !name.trim()}
            className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
          >
            {action}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
