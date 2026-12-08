package runtime

import (
	"strings"
	"sync"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/skill"
)

// skillIndex resolves agent.skills names to loaded documents.
//
// Loading is lazy but cached: a config may declare skills that only one agent
// mounts, and reading every SKILL.md on boot for a process that never runs that
// agent is wasted IO. The cache is per-Loop, so a config reload gets a fresh one.
type skillIndex struct {
	mu     sync.Mutex
	loaded map[string]*skill.Skill
	byName map[string]config.SkillRef
	root   string
}

// buildSkillIndex loads only the skill files the config declares.
//
// A declared skill whose file is missing is a hard error at build time: an agent
// silently running without its methodology is worse than a failed boot, because
// the output looks plausible.
func buildSkillIndex(cfg *config.Config) (*skillIndex, error) {
	idx := &skillIndex{
		loaded: map[string]*skill.Skill{},
		byName: map[string]config.SkillRef{},
		root:   cfg.Root,
	}
	for _, ref := range cfg.Skills {
		if ref.Path != "" && ref.Dir != "" {
			return nil, core.NewError(core.CodeConfigInvalid,
				"skill %q: set either path or dir, not both", ref.Name)
		}
		if ref.Path == "" && ref.Dir == "" {
			return nil, core.NewError(core.CodeConfigInvalid,
				"skill %q: needs path or dir", ref.Name)
		}

		if ref.Dir != "" {
			dir := resolvePath(cfg.Root, ref.Dir)
			skills, err := skill.LoadDir(dir)
			if err != nil {
				return nil, err
			}
			if len(skills) == 0 {
				return nil, core.NewError(core.CodeConfigInvalid,
					"skill dir %q contains no */SKILL.md", dir)
			}
			for _, s := range skills {
				idx.loaded[s.Name] = s
				idx.byName[s.Name] = ref
			}
			continue
		}

		path := resolvePath(cfg.Root, ref.Path)
		s, err := skill.Load(ref.Name, path)
		if err != nil {
			return nil, err
		}
		idx.loaded[s.Name] = s
		idx.byName[s.Name] = ref
	}
	return idx, nil
}

// render returns the prompt block for the named skills.
func (i *skillIndex) render(names []string) (string, error) {
	if i == nil || len(names) == 0 {
		return "", nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()

	out := make([]*skill.Skill, 0, len(names))
	for _, name := range names {
		s, ok := i.loaded[name]
		if !ok {
			known := make([]string, 0, len(i.loaded))
			for k := range i.loaded {
				known = append(known, k)
			}
			sortStrings(known)
			return "", core.NewError(core.CodeConfigInvalid,
				"agent references unknown skill %q (declared: %s)",
				name, strings.Join(known, ", "))
		}
		out = append(out, s)
	}
	return skill.Render(out), nil
}

// withSkills appends the rendered skill block to an agent's system prompt.
func (i *skillIndex) withSkills(agent config.Agent) (string, error) {
	block, err := i.render(agent.Skills)
	if err != nil {
		return "", err
	}
	if block == "" {
		return agent.SystemPrompt, nil
	}
	if strings.TrimSpace(agent.SystemPrompt) == "" {
		return block, nil
	}
	return agent.SystemPrompt + "\n\n" + block, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
