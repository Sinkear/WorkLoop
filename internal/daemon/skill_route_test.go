package daemon

import "testing"

// Host-first VOD skill routing (Issue #4, defect 2). These cases pin the
// DECISION, which the previous delivery only stated in a SKILL.md: a workloop
// chat must never fall through to the generic external collector, even when
// that collector is also selected for the agent.
func TestResolveVODRoutePrefersBundledSkillForWorkloopHost(t *testing.T) {
	tests := []struct {
		name          string
		skills        []chatSkill
		wantAvailable bool
	}{
		{"bundled+external selected", []chatSkill{{Name: "workloop-vod"}, {Name: "huawei-cloud-vod-collector"}}, true},
		{"only external selected", []chatSkill{{Name: "huawei-cloud-vod-collector"}}, false},
		{"only bundled selected", []chatSkill{{Name: "workloop-vod"}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveVODRoute("workloop", "AiToolsTeam/workloop", tc.skills)
			if got.Skill != "workloop-vod" {
				t.Fatalf("skill = %q, want the repo-bundled workloop-vod", got.Skill)
			}
			if got.External {
				t.Fatal("workloop host must not route to the generic external collector")
			}
			if got.Repo != "AiToolsTeam/workloop" {
				t.Fatalf("repo = %q, want the host repo", got.Repo)
			}
			if got.Available != tc.wantAvailable {
				t.Fatalf("available = %v, want %v (brief must not point at a missing skill)", got.Available, tc.wantAvailable)
			}
		})
	}
}

func TestResolveVODRouteUsesGenericCollectorForForeignHost(t *testing.T) {
	got := resolveVODRoute("officeace", "", []chatSkill{{Name: "huawei-cloud-vod-collector"}})
	if got.Skill != "huawei-cloud-vod-collector" || !got.External || !got.Available {
		t.Fatalf("route = %+v, want the generic collector available for a non-workloop host", got)
	}
	if got2 := resolveVODRoute("", "", []chatSkill{{Name: "huawei-cloud-vod-collector"}}); !got2.External {
		t.Fatalf("unknown host route = %+v, want the generic collector", got2)
	}
	if got3 := resolveVODRoute("officeace", "", nil); got3.Skill != "" || got3.Available {
		t.Fatalf("no skills route = %+v, want empty", got3)
	}
}