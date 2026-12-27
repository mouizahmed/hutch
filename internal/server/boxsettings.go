package server

import (
	"cmp"
	"slices"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Every setting of a box or a terminal is resolved here, whichever way it is
// asked for. A client sends only what its user chose.

// settingsWith is your settings with text, environment e's hutch.toml (zero and
// nil outside one), over them.
func (s *Server) settingsWith(e api.Environment, text []byte) (*config.Config, error) {
	base, err := s.settings()
	if err != nil {
		return nil, err
	}
	docs := []*config.Doc{base.Doc(config.Machine), base.Doc(config.User)}
	if len(text) > 0 {
		doc, err := config.Parse(config.Environment, "hutch.toml", text)
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	cfg := config.New(docs...)
	cfg.EnvironmentID = grantsID(e)
	return cfg, nil
}

// environmentSettings is settingsWith e's hutch.toml as it is now.
func (s *Server) environmentSettings(e api.Environment) (*config.Config, error) {
	var text []byte
	if e.ID != "" {
		var err error
		if text, err = s.environmentTOML(e); err != nil {
			return nil, err
		}
	}
	return s.settingsWith(e, text)
}

// boxSettings is environmentSettings of the environment box id is in.
func (s *Server) boxSettings(id string) (*config.Config, error) {
	b, err := s.store.box(id)
	if err != nil {
		return nil, err
	}
	var e api.Environment
	if b.Environment != "" {
		if e, err = s.store.environment(b.Environment); rpc.KindOf(err) == rpc.NotFound {
			e = api.Environment{}
		} else if err != nil {
			return nil, err
		}
	}
	return s.environmentSettings(e)
}

// applySettings gives n, a new box that copies no box's disk, what its
// environment's settings and yours say of it, where the request didn't choose.
// The network is settle's (newNetwork, copyNetwork).
func (s *Server) applySettings(n *newBox) error {
	cfg, err := s.environmentSettings(n.env)
	if err != nil {
		return err
	}
	if err := cfg.Unsupported(); err != nil {
		return rpc.Errorf(rpc.Invalid, "%v", err)
	}
	n.settings = cfg
	n.Idle = api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")}
	if n.row.logins == loginsProfile && n.Credentials == nil {
		n.Credentials = append([]string{}, cfg.List("credentials")...)
		if n.env.Isolated {
			n.Credentials = []string{}
		}
	}
	// The default template has a size of its own, which only one you set replaces:
	// without one the box starts from the template's memory, with no cold boot.
	if n.row.disk == diskDefault {
		vcpus, memMiB, err := setSize(cfg)
		if err != nil {
			return err
		}
		n.VCPUs, n.MemMiB = cmp.Or(n.VCPUs, vcpus), cmp.Or(n.MemMiB, memMiB)
	}
	// Other boxes start at the size of the disk they're made from.
	if n.row.disk == diskImage {
		n.VCPUs = cmp.Or(n.VCPUs, int(cfg.Int("size.cpu")))
		n.MemMiB = cmp.Or(n.MemMiB, int(cfg.Size("size.memory")>>20))
		n.diskBytes = cmp.Or(n.diskBytes, cfg.Size("disk.size"))
	}
	return nil
}

// setSize is size.cpu and size.memory (in MiB) as cfg sets them, 0 for one it
// leaves at its default.
func setSize(cfg *config.Config) (vcpus, memMiB int, err error) {
	cpu, err := cfg.Get("size.cpu")
	if err != nil {
		return 0, 0, err
	}
	memory, err := cfg.Get("size.memory")
	if err != nil {
		return 0, 0, err
	}
	if cpu.Layer != config.Default {
		vcpus = int(cfg.Int("size.cpu"))
	}
	if memory.Layer != config.Default {
		memMiB = int(cfg.Size("size.memory") >> 20)
	}
	return vcpus, memMiB, nil
}

// withheld is what e's hutch.toml, in cfg, asks for and doesn't get.
func withheld(cfg *config.Config, e api.Environment) []api.ConfigSetting {
	if cfg == nil {
		return nil
	}
	var out []api.ConfigSetting
	for _, s := range cfg.Withheld() {
		out = append(out, api.ConfigSettingOf(s))
	}
	// An isolated environment's boxes take no logins, granted or not.
	if e.Isolated {
		out = slices.DeleteFunc(out, func(s api.ConfigSetting) bool { return s.Key == "credentials" })
	}
	return out
}
