# The web console

The web console is Hutch's interactive view: every project, box, and terminal, an agent's changes, and the machine's settings, in your browser. The CLI does the same work one command at a time.

## Open it

```sh
hutch web
```

This prints a one-time sign-in link that expires in two minutes. When the machine is reached over SSH and the console listens only on its loopback, it also prints the `ssh -N -L …` command that forwards the console's port, and its preview port, to your computer. Open the link after the tunnel is up. Signing in sets a browser session; running `hutch web` again gives a new link.

If the lead is on your tailnet (`hutch machine tailnet up`, or the Tailscale panel on the Machines page), `hutch web` also prints a link on its tailnet name, which works from your phone with no tunnel. See [Reach the lead over your tailnet](networking.md#reach-the-lead-over-your-tailnet).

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
- **Machines:** each machine's role, state, and room, and for admins the doctor, upgrades, and the lead's Tailscale node. See [several machines](machines.md).
- **Agents & Proxying:** agent logins and the model gateway. See [agents, logins, and MCPs](agents.md).
- **Agent config, Config, API keys, and Events:** the user layer, settings, API tokens, and the machine's event log.

Forwarding a box's port to your own computer's loopback is a CLI command: `hutch forward`.
