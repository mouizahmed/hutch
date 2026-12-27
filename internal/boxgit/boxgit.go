// Package boxgit configures read-only Git commands in a box's checkout.
package boxgit

// readOnly is the environment with which Git only reads. diff pays no heed to
// GIT_OPTIONAL_LOCKS: without the setting, it locks and rewrites the index when
// a file was touched and not changed.
const readOnly = "GIT_OPTIONAL_LOCKS=0 GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=diff.autoRefreshIndex GIT_CONFIG_VALUE_0=false"

// ReadOnlyShell is that environment as a script's first line.
const ReadOnlyShell = "export " + readOnly + "\n"
