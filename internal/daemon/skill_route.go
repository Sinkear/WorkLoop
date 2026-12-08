package daemon

import (
	"strings"

	"github.com/Sinkear/workloop/internal/service"
)

// VOD / Issue skill routing (Issue #4, defect 2).
//
// The original bug was a ROUTING bug: workloop's own chat handed the request to
// the generic external VOD collector, which asked "which product?" and did not
// even list workloop. The fix is a decision made here, not prose in a skill
// file, so it is directly testable:
//
//   - host == workloop → the repo-bundled `workloop-vod` skill owns the
//     procedure and the Issue lands on the host repo — the generic collector is
//     never chosen, even when it is also selected for the agent;
//   - host == some other configured host → that host's generic collector is the
//     applicable procedure (workloop-vod is workloop's shipped skill);
//   - host unknown → generic collector if selected, and the product question is
//     still needed.
const (
	bundledVODSkill  = "workloop-vod"
	externalVODSkill = "huawei-cloud-vod-collector"
)

// vodSkillRoute is the routing decision for one chat: the skill that owns the
// VOD/Issue procedure, the repo the resulting Issue must land on, whether that
// procedure is the generic external collector, and whether the skill is
// actually staged for this agent (a brief must not point at a missing skill).
type vodSkillRoute struct {
	Skill     string
	Repo      string
	External  bool
	Available bool
}

// resolveVODRoute applies the host-first rule above. An empty Skill means no
// VOD procedure applies (neither skill is relevant).
func resolveVODRoute(host, hostRepo string, skills []chatSkill) vodSkillRoute {
	has := func(name string) bool {
		for _, s := range skills {
			if strings.EqualFold(strings.TrimSpace(s.Name), name) {
				return true
			}
		}
		return false
	}
	host = strings.TrimSpace(host)
	hostRepo = strings.TrimSpace(hostRepo)
	bundled, external := has(bundledVODSkill), has(externalVODSkill)

	if strings.EqualFold(host, service.DefaultHostProduct) {
		// The bundled skill wins by name even when it is not selected: the host
		// identity alone is enough to file straight on the host repo, and the
		// brief says it is not staged rather than silently switching collectors.
		return vodSkillRoute{Skill: bundledVODSkill, Repo: hostRepo, Available: bundled}
	}
	if host != "" {
		// A different, known host: workloop-vod does not apply, its collector
		// does. Nothing to route when that collector is not staged.
		if !external {
			return vodSkillRoute{}
		}
		return vodSkillRoute{Skill: externalVODSkill, Repo: hostRepo, External: true, Available: true}
	}
	if external {
		return vodSkillRoute{Skill: externalVODSkill, External: true, Available: true}
	}
	if bundled {
		return vodSkillRoute{Skill: bundledVODSkill, Repo: hostRepo, Available: true}
	}
	return vodSkillRoute{}
}