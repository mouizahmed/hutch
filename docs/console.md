# The web console

The web console is Hutch's interactive view: every project, box, and terminal, an agent's changes, and the machine's settings, in your browser. The CLI does the same work one command at a time.

## Open it

```sh
hutch web
```

This prints a one-time sign-in link that expires in two minutes. When the machine is reached over SSH and the console listens only on its loopback, it also prints the `ssh -N -L …` command that forwards the console's port, and its preview port, to your computer. Open the link after the tunnel is up. Signing in sets a browser session; running `hutch web` again gives a new link.

If the lead is on your tailnet (`hutch machine tailnet up`, or the Tailscale panel on the Machines page), `hutch web` also prints a link on its tailnet name, which works from your phone with no tunnel. See [Reach the lead over your tailnet](networking.md#reach-the-lead-over-your-tailnet).

## Sign in with Tailscale

On a tailnet, Tailscale already knows who is calling. List the Tailscale logins and tags allowed to run this machine, and the console opens for them with no `hutch web` link or API key:

```sh
hutch config set --machine api.tailscale_allow you@example.com,tag:ops
```

This covers requests that reach the lead over the tailnet, by either of two routes: through its own node (`hutch machine tailnet up`), or through `api.listen` from a Tailscale address when the lead runs `tailscaled`. For each one, `hutchd` asks Tailscale who is calling (`WhoIs`) and checks the answer against the list:

- **Allowed, with no token.** The caller is the operator, with full admin access. The console shows *Signed in via Tailscale* and the login, or the device's name and tags, where Sign out would be. There is nothing to sign out of: access lasts while the device is in the list.
- **Allowed, with a token.** The token keeps its own scopes and project. A narrow token is not widened because it came from an allowed device. A console session cookie works as before.
- **Not in the list.** Refused (`tailscale_forbidden`), even with a valid admin token or session. This covers the console page too.
- **Tailscale can't say.** If `WhoIs` fails, for example because `tailscaled` isn't running, the request is refused (`tailscale_unverified`). It doesn't fall back to token checks.

A login entry matches a device signed in as that user, ignoring case. A `tag:` entry matches a tagged device. A tagged device never matches a login entry, so a server tagged `tag:ci` can't pass as you.

A browser on your tailnet carries your Tailscale identity on requests that any web page makes, not just the console's. So a request signed in by Tailscale alone has to come from the console's own origin. It's refused (`origin_forbidden`) when its `Origin` is another site, or when the browser marks it cross-site or same-site (`Sec-Fetch-Site`). This includes reads and terminal WebSockets. Scripts and MCP clients send no `Origin`, so they work with no token from an allowed device.

Requests over loopback, such as an SSH tunnel, and from addresses outside the tailnet still need a token or session. Previews keep their own links and share links, and `api.tailscale_allow` doesn't apply to them. With the list empty, the default, Tailscale sign-in is off: reaching the lead over the tailnet still needs a token or session, as above.

## Boxes

The Boxes page lists every box by project, with its state and what its terminals are doing; boxes with an agent waiting for you are grouped at the top. Opening a box shows:

- **Terminals.** Each terminal opens in the console drawer, attached to the same terminal as `hutch attach`. Typing wakes a sleeping box. A terminal keeps running when you close the tab.
- **Git.** The box's checkout: staged, unstaged, untracked, and conflicted files, the commits not yet pushed, each file's diff, and the task diff against the base. You can stage, unstage, or discard a whole file or one hunk, commit, fetch, pull, and push. See [review and deliver work](git.md).
- **Files.** The box's files, to read and edit. The Upload button, or dropping files on the tree, puts files from your computer into the selected folder, up to 32 MiB each; one that already exists is replaced only after you confirm. For larger files, use `hutch cp`.
- **Network.** The box's egress policy and inbound mode, and the ports it listens on, with a preview link for each. See [ports, SSH, and editors](networking.md).
- **Actions.** Sleep and wake, fork, move, resize, save a checkpoint, copy an SSH command, and open the box in VS Code, Cursor, or Zed.

A fork is made on the source's machine. A fork of a project box stays in the project: it starts its own branch (the name you give, else `hutch/<name>`) from the source's work, uncommitted changes included, opens pull requests against the same base, and is backed up on its own.

New boxes start from a project's latest template version, with a prompt for the agent or a command to run.

## Projects and templates

The Projects page registers repositories and shows each one's template: the template box and its state, the peak use of the last build, and the versions. From there you can boot the template box, build, snapshot, and run the template doctor. Setting up a new project's `.hutch/` recipe still starts with `hutch init` in your checkout, which writes the setup prompt for your agent. See [projects and templates](templates.md).

## Everything else

- **Snapshots:** checkpoints, durable backups, and template versions. See [backups and recovery](backups.md).
- **Machines:** each machine's role, state, and room, and for admins the doctor, upgrades, handing the lead to another machine (**Make lead**), and the lead's Tailscale node. See [several machines](machines.md) and [changing the lead](machines.md#changing-the-lead).
- **Agents & Proxying:** agent logins and the model gateway. See [agents, logins, and MCPs](agents.md).
- **Agent config, Config, API keys, and Events:** the user layer, effective settings by layer (filterable by project and machine) with fleet, user, and per-machine TOML editors, API tokens, and the machine's event log.

Forwarding a box's port to your own computer's loopback is a CLI command: `hutch forward`.
