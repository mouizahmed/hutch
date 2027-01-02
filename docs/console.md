---
title: "The web console"
description: "See every environment, box and terminal, and review changes, in your browser."
---

The web console is Hutch's interactive view: every environment, box, and terminal, an agent's changes, and the machine's settings, in your browser. The CLI does the same work one command at a time.

## Open it

```sh
hutch web
```

This prints a one-time sign-in link that expires in two minutes. When the machine is reached over SSH and the console listens only on its loopback, it also prints the `ssh -N -L …` command that forwards the console's port, and its preview port, to your computer. Open the link after the tunnel is up. Signing in sets a browser session that lasts 12 hours, listed on the [Access](#access) page; running `hutch web` again gives a new link. Signing in again in the same browser replaces its session.

If the lead is on your tailnet (`hutch machine tailnet up`, or the **Tailscale** tab of the Machines page), `hutch web` also prints a link on its tailnet name, which works from your phone with no tunnel. With [Tailscale sign-in](#sign-in-with-tailscale) on, that link has no sign-in code, and a code opened from a listed device is used up without making a session. See [Reach the lead over your tailnet](networking.md#reach-the-lead-over-your-tailnet).

## Sign in with a link or a key

A browser that Tailscale doesn't sign in needs a `hutch web` link or an API key. Either starts a session, listed under **Signed-in browsers** on the [Access](#access) page.

- **A link.** Run `hutch web` and open the link it prints. The session has full admin access.
- **A key.** Open the console's address with no link, paste an [API key](api-and-mcp.md) and choose **Sign in**. The session has only that key's access, and ends when the key is revoked or expires.

If `api.listen` is a Tailscale address and your computer isn't on that tailnet, or you want a session where Tailscale would sign you in, go through an SSH tunnel. `hutch web` prints no tunnel command for such an address, so open one yourself:

```sh
ssh -N -L 7420:<api.listen address>:7420 <machine>
```

It prints nothing while it's open; leave it running. For a link, run `hutch web` in another terminal and change the address in the link to `localhost`, as in `http://localhost:7420/#/login?code=…`. Opened unchanged from a device in `api.tailscale_allow`, the link is used up without making a session. For a key, open `http://localhost:7420`.

## Sign in with Tailscale

On a tailnet, Tailscale already knows who is calling. List the Tailscale logins and tags allowed to run this machine, and the console opens for them with no `hutch web` link or API key:

```sh
hutch config set --machine api.tailscale_allow you@example.com,tag:ops
```

This covers requests that reach the lead over the tailnet, by either of two routes: through its own node (`hutch machine tailnet up`), or through `api.listen` from a Tailscale address when the lead runs `tailscaled`. For each one, `hutchd` asks Tailscale who is calling (`WhoIs`) and checks the answer against the list:

- **Allowed, with no token.** The caller is the operator, with full admin access. The console shows *Signed in via Tailscale* and the login, or the device's name and tags, where Sign out would be. There is nothing to sign out of: access lasts while the device is in the list.
- **Allowed, with a token.** The token keeps its own scopes and environment. A narrow token is not widened because it came from an allowed device. A console session cookie works as before. So does pasting a narrow API key: that browser gets a session with the key's limits.
- **Not in the list.** Refused (`tailscale_forbidden`), even with a valid admin token or session. This covers the console page too.
- **Tailscale can't say.** If `WhoIs` fails, for example because `tailscaled` isn't running, the request is refused (`tailscale_unverified`). It doesn't fall back to token checks.

A login entry matches a device signed in as that user, ignoring case. A `tag:` entry matches a tagged device. A tagged device never matches a login entry, so a server tagged `tag:ci` can't pass as you.

A browser adds your sign-in, your Tailscale identity or the console's session cookie, to requests that any web page makes, a box's previewed app included. So a request signed in by either has to come from the console's own origin: the same scheme, host and port. This covers reads, terminal WebSockets and forwarded ports, and anything else is refused (`origin_forbidden`). Behind a reverse proxy that ends TLS, the proxy has to send `X-Forwarded-Proto: https`.

A script or MCP client with no token works from an allowed device. Over HTTPS it needs nothing more. Over plain HTTP, a `GET` looks the same as one another website made your browser send, so send the header `X-Hutch-Request: 1` with it:

```sh
curl -H "X-Hutch-Request: 1" http://homelab:7420/v1/boxes
```

`POST`, `PATCH`, `PUT` and `DELETE` need no header, so MCP clients are unaffected. A request with a bearer token or `?token=` isn't held to any of this.

Requests over loopback, such as an SSH tunnel, from the lead's own machine, and from addresses outside the tailnet still need a token or session. Previews keep their own links and share links, and `api.tailscale_allow` doesn't gate them; a preview link made while signed in by Tailscale does end when the list stops letting you in. With the list empty, the default, Tailscale sign-in is off: reaching the lead over the tailnet still needs a token or session, as above.

## Notifications on your phone

The console can push a notification to your phone, or any browser, when an agent wants you (`bell`) or finishes (`exited`), and when [backups stop or start working](backups.md#knowing-backups-work) (`backup-failing`, `backup-restored`). This works with the console closed, and tapping the notification opens the box. It works whether or not `notify.command` is set. Each machine has its own VAPID key for signing pushes. The key is made on first use and kept sealed in the lead's database, so it moves with the lead.

Browsers allow push only on HTTPS pages, or on `localhost` (an SSH tunnel counts). A phone needs HTTPS, from either of:

- **The lead's tailnet node.** Turn on MagicDNS and HTTPS certificates in your Tailscale admin console (DNS page). The node then serves the console at `https://hutch-<machine>.<tailnet>.ts.net/`; see [Reach the lead over your tailnet](networking.md#reach-the-lead-over-your-tailnet).
- **A reverse proxy with a certificate** in front of `api.listen`. Add its name to `api.hosts`, and have it set `X-Forwarded-Proto: https`.

Install the console as an app, then turn notifications on from it:

- **iPhone and iPad** (iOS 16.4 or later). Open the HTTPS console in Safari, tap Share, then **Add to Home Screen**. Open Hutch from the Home Screen and sign in. iOS gives push only to the Home Screen app. The app keeps its own sign-in, separate from Safari's, and a `hutch web` link opens in Safari, not in the app. So sign the app in by pasting an API key (`hutch api token create`), or list your Tailscale login in `api.tailscale_allow` ([Sign in with Tailscale](#sign-in-with-tailscale)).
- **Android.** Open the HTTPS console in Chrome, then use **Install app** or **Add to Home screen** in the menu. Push also works in the browser tab without installing.
- **Desktop browsers.** Nothing to install. Brave has push off: turn on **Use Google services for push messaging** in `brave://settings/privacy`, then restart it.

Then open **Access**. Under **Notifications**, tap **Notify this device** and allow notifications. **Send test** (or `hutch notify test`) runs `notify.command` if it's set, pushes a test notification to every device, and reports how many pushes the push services accepted.

The list under Notifications shows every subscribed device, with its push service and its last delivery. **Remove** next to a device unsubscribes it. A device whose subscription has expired is dropped when its push service says so (404 or 410), for example after the app is deleted or the site's data is cleared. The API is `GET /v1/push`, `POST /v1/push/devices` and `DELETE /v1/push/devices/{id}`, all admin only.

A push about an agent carries the box name, the terminal number and its title; one about backups names no box. Either way it's encrypted for the device. It goes through the device's push service: Apple's, Google's or Mozilla's.

## Access

The Access page shows who can reach Hutch over the network. On the machine itself, over SSH too, root and members of the `hutch` group have full control through the `hutch` CLI and `hutch mcp`. They aren't listed here: remove them on the server.

- **Tailscale:** the logins and tags in `api.tailscale_allow`, which stay signed in until removed there or in Tailscale; the one that signed this browser in is marked. Not shown when the list is empty.
- **Signed-in browsers:** each browser signed in by a `hutch web` link or a pasted API key, with its address (the Tailscale device name where there is one), when it signed in, was last used and ends. **Sign out** ends one session and what it has open; **Sign out all** ends every one, yours too. A session from a pasted key has only that key's access, and ends when the key is revoked or expires. Signing out doesn't stop [notifications](#notifications-on-your-phone): remove those devices under Notifications. The API is `GET /v1/sessions`, `DELETE /v1/sessions` and `DELETE /v1/sessions/{id}`, and `hutch api session ls|rm`.
- **API keys:** create and revoke them (one with the `logins` scope can be limited to some credential profiles), and copy an MCP client config.
- **Notifications:** **Send test** and the devices that get pushes.

## Boxes

The Boxes page lists every box with what its terminals are doing, its environment, its uncommitted changes and unpushed commits, and its size. Boxes with an agent waiting for you come first, then the running ones. Search them, or filter by environment or state. Tick boxes to wake, put to sleep or delete several at once.

**Run once** runs one command in a new box, from the `base` image unless you name another, and shows its output, errors and exit code when it ends. The box is deleted then, or when you close the dialog. To copy files in, or set the box's size or network, use [`hutch run`](boxes.md) or `POST /v1/run`.

A box's page has its state and work at the top, then three tabs: **Overview** (its terminals and listening ports), **Network** and **Settings** (its profile, [GitHub account](agents.md#github-accounts), size, machine, [when it will be deleted](boxes.md#change-when-a-box-is-deleted), [keeping it awake](boxes.md#keep-a-box-awake) and API keys). From it you use:

- **Terminals.** **New thread** starts an agent or a shell. Each terminal opens in the console drawer, attached to the same terminal as `hutch attach`. Typing wakes a sleeping box. A terminal keeps running when you close the tab.
- **Prompt.** Gives an agent a task and shows each step: what it says, the commands it runs with their output, and the tokens used. It goes on when you close the panel or the page: open the panel again to see it. **History** has the box's earlier conversations, however they were started; open one to read it or reply. **Stop** ends the agent and the commands it was running. **Options** has the provider, model, reasoning effort, autonomy and folder. Attach up to 10 files or images, 32 MiB each, with the paperclip, by pasting, or by dropping them on the panel: each goes into the box at once, which wakes a sleeping one, and the agent is told to [read it](api-and-mcp.md#attach-files).
- **Git.** The box's checkout: staged, unstaged, untracked, and conflicted files, the commits not yet pushed, each file's diff, and the task diff against the base. You can stage, unstage, or discard a whole file or one hunk, commit, fetch, pull, and push. **Add repository** clones another one into the box; it lists the repositories of the box's [GitHub account](agents.md#github-accounts). For a box without an environment you choose the account there, and the box uses it from then on. See [review and deliver work](git.md).
- **Files.** The box's files, to read and edit. **New** → **Upload files**, or dropping files on the list, puts files from your computer into the selected folder, up to 32 MiB each; one that already exists is replaced only after you confirm. For larger files, use `hutch cp`.
- **Ports.** What the box listens on, with a preview link for each, on [an address of its own](networking.md#preview-addresses).
- **Desktop.** For a box with [a desktop](templates.md#a-desktop), a button beside **Console** opens it in its own tab, to watch or take over. A dot on the button says the desktop is in use: someone has it open, or it had input, from a person or an agent, in the last few seconds. For a sleeping box it asks before waking it. A browser runs a desktop only over HTTPS or on localhost: in a console opened over plain HTTP, the button says so and offers the machine's HTTPS address, or says how to get one. See [Open a desktop](networking.md#open-a-desktop).
- **Network.** The box's egress policy and inbound mode. Edits you haven't applied stay when the box changes, and the card says so if its network was changed somewhere else. In the CLI, use `hutch network <box>` to manage policy and `hutch preview <box> <port>` to get a link. See [ports, SSH, and editors](networking.md).
- **Save snapshot.** Keeps the box as it is under a name, to [start other boxes from](boxes.md#snapshots). A sleeping box stays asleep, and a running one runs on.
- **Profile.** The [credential profile](agents.md#credential-profiles) its logins come from. With more than one profile you can [move the box to another](agents.md#move-a-box-to-another-profile); the page then names the terminals whose agents need a restart, with a button for each.
- **Connect.** Open the box in VS Code, Cursor, or Zed, or copy the SSH or [`hutch local`](handoff.md) command.
- **Actions.** Sleep and wake; **⋯** has run a command, fork, save a snapshot, [add a desktop](boxes.md#add-a-desktop) to a box without one, and delete. Resize and move are in Settings.

Leave the fork's name and branch empty and it is named `<source>-fork-` and four hex digits, on `hutch/<name>`. A fork is made on the source's machine. A fork of an environment's box stays in the environment: it starts its own branch (the name you give, else `hutch/<name>`) from the source's work, uncommitted changes included, opens pull requests against the same base, and is backed up on its own. **Remove after**, like `1h` or `2d`, deletes the fork when that has passed.

After an upgrade, a console that was already open says so and offers **Reload**; until then it runs the version it was opened with.

Creating, forking, moving, resizing, saving a snapshot, deleting, opening a pull request, and building or publishing a template go on in the background: the dialog closes, a message says how it ends, and a new box is listed as `creating` meanwhile. If it fails, **Show** brings the dialog back as you left it; **View log** opens the output of a move, a resize or template work.

New boxes start from an environment's [template version in use](templates.md#go-back-to-an-earlier-version), a box or its Git work, a saved snapshot, or an image, with a prompt for the agent or a command to run. For an image it shows the size the box gets if you leave vCPUs and memory empty. With more than one machine you can choose the one a box of an environment, Git work or an image is made on; otherwise Hutch chooses. A copy of a box or a snapshot is made where its source is. A box of an image can also be given fewer or more of its profile's **Logins** than it gets on its own, and another [GitHub account](agents.md#github-accounts) than the main one, or none. Other boxes get the logins of what they are made from.

## Snapshots

The Snapshots page lists every saved snapshot you can see, with its environment, the box it was saved from, its date and size, those of boxes outside an environment too. Search by name or box, or filter by environment; **No environment** has those in none. The sidebar shows how many there are. Tick snapshots to delete several at once. **New box** starts a box from one, and deleting one leaves the boxes started from it.

## Environments and templates

The Environments page lists each environment and its template: the template box and its state, the peak use of the last build, and the versions. Tick environments to publish their templates or delete several at once. An environment's page can boot the template box, put it to sleep, wake or delete it, build, publish, and run the template doctor, from any of its three tabs; the box's size opens `hutch.toml`, where it's set. **Overview** has its boxes, its **Snapshots**: template versions (with **Use this version** to [go back to an earlier one](templates.md#go-back-to-an-earlier-version)) and the saved snapshots of its boxes, and [past builds](templates.md#past-builds). An environment with saved snapshots can't be deleted; the delete dialog names them. **Setup** has what a build is made from: its [repositories](templates.md#repositories), its [recipe](templates.md#the-recipe), to edit, import and restore, and its secret files. **Settings** has its name and slug (the slug can't change while it has boxes or snapshots, which are named after it), its [GitHub account](agents.md#github-accounts), [credential profile](agents.md#credential-profiles) and isolation, and deletes it. When the environment has [changed since](templates.md#after-a-change-to-an-environment), it offers to apply the config to running boxes or rebuild the template; after applying, it says for how many boxes that failed. **Add environment** takes any number of repositories from one of the accounts you're signed in to, each at its own path, or none, and can mark it [isolated](templates.md#isolated-environments); a size or image chosen there is saved in its `hutch.toml`, so every build has it. See [environments and templates](templates.md).

Use `hutch env rename <environment> --name <name> --slug <slug>` to change an environment's name or slug from the CLI.

## Config

The Config page has three tabs.

**Settings** lists every [setting](reference/settings.md) by section, with what it does, its default and its limits. Each section folds to its header, which says how many of its settings are changed; the browser remembers which you left open. Internal tunables, like `threads.echo_window`, are folded under **Internal settings**. Search them, which shows every match unfolded, choose an environment or a machine to see the values as they resolve there, or turn on **Changed only**.

- A switch or menu saves at once. A text box saves with **Save** or Enter, and Escape puts it back. Lists are comma-separated. A value the server refuses shows why on the row, and changes nothing.
- A change goes to your config or the machine config, whichever the setting allows; one in both stays in the layer it's set in. With a machine chosen, a setting that can differ between machines is saved to [that machine's own config](configuration.md).
- A changed setting says where it's set. **Reset** removes it there.
- A setting only an environment's `hutch.toml` can hold, or that the chosen environment's already sets, links to that environment.
- Some apply only after hutchd restarts, and say so.
- Changing `api.listen`, `api.hosts`, `api.tailscale_allow` or `api.web` asks first, since it can cut off the page.

**Edit as TOML** edits the machine config, your config and each machine's own, comments and all. **Box identity** lists the hosts that get a signed [box identity](security.md#box-identity).

The API is `GET /v1/config/explain`, and `PUT` and `DELETE` on `/v1/config/user/{key}` and `/v1/config/machine/{key}` (`?on=<machine>` for one machine's own). In the CLI, use `hutch config explain`, `set` and `unset`.

## Backups

The **Backups** tab of the Machines page is for admins.

Without a bucket, **Set up backups** takes two steps. First pick the provider (AWS S3, Cloudflare R2, or another S3-compatible one) and give the bucket's name and access key. Then type a [recovery passphrase](backups.md#the-recovery-passphrase) twice and tick that you've saved it. Hutch doesn't store it, and without it nobody can read the backups. If a check fails, the dialog says why and keeps what you typed. [What setup checks](backups.md#what-setup-checks) is the same as in the CLI.

A browser can't save the bucket's details for a restore: run `hutch machine bucket` once on your computer.

With a bucket, the tab has:

- **Replace key:** give the machine a new access key, then revoke the old one at your provider. Run `hutch machine bucket` on your computers, whose saved details hold the old key.
- **Change passphrase:** you don't need the old one. Saved details on your computers still open with it, so run `hutch machine bucket` there. If it leaked, replace the access key too.
- **Check passphrase:** says whether the one you have is right.
- **Change bucket:** the same two steps as setting one up, for an empty bucket. Your boxes upload again, and the old bucket is left as it is: keep it until the tab stops saying how many are still to upload. The counts update by themselves. Run `hutch machine bucket` on your computers.
- **Disconnect:** type the bucket's name. Losing the machine would then lose its boxes. Nothing is deleted from the bucket.

After **Change bucket** or **Disconnect**, `hutchd` restarts and running boxes keep running. The tab says so and comes back by itself.

While something [is in the way](backups.md#change-or-disconnect-the-bucket), neither is done: the dialog lists each thing with what to do, and a link to the machine, box, snapshot, environment or operation log.

## Everything else

- **Machines:** each machine's role, state, and room, and how many more boxes of each size fit on it. A machine folds to its header; with more than three they start folded, and the browser remembers the ones you fold or open. Admins can also upgrade the machines, hand the lead to another one (**Make lead**), and open three more tabs: **Backups** has the backup bucket, how many boxes, snapshots and template versions are [backed up](backups.md#knowing-backups-work), and its clean-up, **Tailscale** the lead's own node, and **Doctor** the checks, with the ones to act on first. A tab's name shows when its bucket or checks have a problem. See [several machines](machines.md) and [changing the lead](machines.md#changing-the-lead).
- **Agents:** credential profiles and their logins. The switcher at the top picks the profile you're changing: add one (+), rename or delete it, or star it as the default. The Providers section holds that profile's sign-ins, API keys and custom providers. Agent cards set its default agent and each agent's default provider, model and reasoning effort. Then come your GitHub accounts, which no profile holds: sign in to another, star the main one, and open one to set the name and email of its commits. The **Config** tab is a read-only inspector for the synced user layer pushed by `hutch user sync` (agent config files, MCP servers, fallback Git identity, and `user-setup.sh`). The new-box and new-environment forms pick a profile. See [credential profiles](agents.md#credential-profiles) and [GitHub accounts](agents.md#github-accounts).
- **Config, Events, and Webhooks:** every [setting](#config), the machine's event log, and the endpoints hutchd posts box events to.

Forwarding a box's port to your own computer's loopback is a CLI command: `hutch forward`.
