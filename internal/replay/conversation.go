package replay

import (
	"crypto/sha256"
	"encoding/json"
	"sort"

	"github.com/solasamuel/llmtap/internal/model"
)

// Conversations groups cases that are turns of one conversation. An agent
// sends, at every step, the whole conversation so far; so one case is a
// later turn of another when its messages begin with all of the other's,
// under the same provider and system prompt, from the same agent and
// through the same route.
//
// Each group is in turn order, shortest request first, and the groups
// are ordered by their first case. A case that extends no other and is
// extended by none is a group of one. A conversation that forks is one
// group.
func Conversations(cases []model.Case) [][]model.Case {
	if len(cases) == 0 {
		return nil
	}
	parent := parents(cases)
	root := func(i int) int {
		for parent[i] >= 0 {
			i = parent[i]
		}
		return i
	}
	byRoot := map[int][]int{}
	for i := range cases {
		r := root(i)
		byRoot[r] = append(byRoot[r], i)
	}
	groups := make([][]model.Case, 0, len(byRoot))
	for _, members := range byRoot {
		sort.SliceStable(members, func(a, b int) bool {
			ca, cb := cases[members[a]], cases[members[b]]
			if la, lb := len(ca.Canonical.Messages), len(cb.Canonical.Messages); la != lb {
				return la < lb
			}
			return ca.ID < cb.ID
		})
		group := make([]model.Case, len(members))
		for i, m := range members {
			group[i] = cases[m]
		}
		groups = append(groups, group)
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a][0].ID < groups[b][0].ID })
	return groups
}

// LastTurns returns the cases that no other case continues: the last
// turn of each conversation, and every case that stands alone. They are
// the ones that exercise the whole of what was captured; the earlier
// turns are prefixes of them. The order of the input is kept.
func LastTurns(cases []model.Case) []model.Case {
	if len(cases) == 0 {
		return nil
	}
	continued := make([]bool, len(cases))
	for _, p := range parents(cases) {
		if p >= 0 {
			continued[p] = true
		}
	}
	var out []model.Case
	for i, c := range cases {
		if !continued[i] {
			out = append(out, c)
		}
	}
	return out
}

// parents finds, for each case, the case whose conversation it continues
// most directly: the one with the longest run of messages that is a
// proper prefix of its own. -1 means none.
//
// A conversation is named by a running hash: of the provider, the agent,
// the route and the system prompt, then of each message in turn. Two requests with the same hash
// after n messages agree on those n.
func parents(cases []model.Case) []int {
	type hash = [sha256.Size]byte
	whole := map[hash]int{} // the hash of a case's whole conversation → the case
	chains := make([][]hash, len(cases))
	for i, c := range cases {
		// The agent and the route are part of the name: two agents, or
		// one agent on two routes, saying the same things are having two
		// conversations.
		h := sha256.Sum256([]byte(c.Provider + "\x00" + c.Agent + "\x00" + c.RouteName() + "\x00" + c.Canonical.SystemText()))
		chain := make([]hash, 0, len(c.Canonical.Messages))
		for _, m := range c.Canonical.Messages {
			raw, _ := json.Marshal(m)
			h = sha256.Sum256(append(h[:], raw...))
			chain = append(chain, h)
		}
		chains[i] = chain
		if len(chain) > 0 {
			if _, taken := whole[h]; !taken {
				whole[h] = i // of two identical requests, the first stands for both
			}
		}
	}
	parent := make([]int, len(cases))
	for i, chain := range chains {
		parent[i] = -1
		for n := len(chain) - 2; n >= 0; n-- {
			if p, ok := whole[chain[n]]; ok && p != i {
				parent[i] = p
				break
			}
		}
	}
	return parent
}
