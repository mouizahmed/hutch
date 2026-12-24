# Set up {{.Slug}} for Hutch

Hutch runs coding agents, each in its own isolated Linux box. Every box of this
environment is forked from a template built from the environment's recipe: an image from
a Dockerfile, then the code, then the scripts below. Your job is to write that recipe in
`{{.Dir}}/`, for me to review and save.

You are in the environment's template box, started from the default image, as `dev` (use
`sudo` for root). Try every command here before you put it in a file. The box is thrown
away when the template is built.

## The code
{{if .Repos}}
{{range .Repos}}- `{{.Repo}}` at `/workspace{{if ne .Path "."}}/{{.Path}}{{end}}`
{{end}}{{if gt (len .Repos) 1}}
There is one recipe for all of them: its scripts set up each one, for example
`(cd /workspace/backend && go mod download)`. If they have setup instructions of their
own, combine them.
{{end}}{{else}}
There is no repository: `/workspace` is empty. Ask me what the environment is for.
{{end}}
## What a box starts from

- Hutch's default image, `{{.DefaultRef}}`: Ubuntu 24.04 ({{.Arch}}) with git, curl,
  tmux, gh, Node {{.Node}} with npm, uv (and Python through it), build-essential, and
  openssh-server, plus agent-browser with a headless Chrome and tuistory (for agents to see
  what they build). No databases or Docker.
- User `dev` (uid 1000) with passwordless sudo. Hutch adds it on top of any image, and
  takes over an image's own uid-1000 user (`ubuntu` in the default image).
- No systemd: Hutch's init runs the box. Long-running services go in `services`.
- The code is cloned under `/workspace`, owned by `dev`, after the image is built.
- Full outbound internet. No inbound access except through Hutch.

## Write these files in `{{.Dir}}/`

1. **`Dockerfile`**: the system. Start with `FROM {{.DefaultRef}}` (or another image the
   project already uses) and install what the code needs to build, run, and test: system
   packages, language runtimes, databases. Its build context is the recipe, so it can
   `COPY` files you add here but not the code: install the code's own dependencies in
   `on-create.sh` instead. `ADD` can't download: use `RUN curl`. Pin versions. Files a
   service writes should be owned by `1000:1000` (the dev user).
2. **`services`** (optional): one command per line for services every box runs, started as
   `dev` by Hutch's init and restarted if they exit, for example
   `postgres -D /var/lib/postgresql/data` or `redis-server`. They are running in the
   template snapshot, so every box starts with them up.
3. **`on-create.sh`** (optional): runs as `dev` in `/workspace` once the code is there, in
   the template and again in every new box, whose branch may be newer than the template.
   Install dependencies and generated files here, incrementally
   (`npm install --prefer-offline`, pending migrations): the template does the slow
   first run, so later runs are fast.
4. **`verify.sh`** (optional, but write one): runs as `dev` after on-create.sh and must
   exit 0, or no template is made. Without it, nothing checks the environment works.
   Prove the code actually works: build it, run a fast test subset, or start the server
   and curl a health endpoint. Stop whatever it starts before it exits.
5. **`hutch.toml`**: the settings, starting with `version = 1`. Give each a one-line
   comment with your reason from what you found in the code:

   ```toml
   version = 1
   size = { cpu = 4, memory = "8G" }   # Next.js build + Postgres + Redis
   disk.size = "50G"                   # node_modules and a 5 GB seed database
   idle_timeout = "10m"
   # network.allow = ["10.0.5.20:5432"]  # only if the code must reach a private host
   ```

   Every box gets this size, so keep it modest. Ask me when unsure.

If the code has a `compose.yaml` for its services, prefer `services` with the same ones
installed in the Dockerfile; Docker inside a box works, but is slower.

Never put secrets in the recipe. If the code needs a file like `.env.local`, tell me
which one: I add it to the environment's secrets.

## Then

Tell me what you wrote and anything you couldn't make work. I will review the files and
save them to the environment's recipe.
