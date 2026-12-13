package daemon

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/store"
)

// SetOrder is the operator's order of a sidebar list, live, archived or a
// team's, as the lines in it from the top. A team's agents are drawn in
// its own list only: in the live list it is one line, so they move within
// it alone.
func (m *Manager) SetOrder(list string, lines []string) error {
	if _, team := store.TeamOf(list); !team && list != store.LiveList && list != store.ArchivedList {
		return badRequest(fmt.Errorf("the list is %q, %q or a team's, not %q", store.LiveList, store.ArchivedList, list))
	}
	if len(lines) > 10000 {
		return badRequest(errors.New("too many lines"))
	}
	seen := map[string]bool{}
	for _, l := range lines {
		if l == "" || seen[l] {
			return badRequest(fmt.Errorf("line %q is empty or given twice", l))
		}
		seen[l] = true
	}
	return m.store.SetOrder(list, lines)
}

// Order is every sidebar list from the top, dividers and teams included,
// with the teams, for each UI to draw the one sidebar.
func (m *Manager) Order() (api.AgentOrders, error) {
	ls, err := m.store.Lists()
	if err != nil {
		return api.AgentOrders{}, err
	}
	teams, err := m.store.Teams()
	if err != nil {
		return api.AgentOrders{}, err
	}
	runs, err := m.teamsWithRuns(teams)
	if err != nil {
		return api.AgentOrders{}, err
	}
	return api.AgentOrders{Live: ls[store.LiveList], Archived: ls[store.ArchivedList], Teams: runs}, nil
}

// orderAgents puts the lines the operator ordered first in the live list,
// in that order, and the rest after them as they were: a line not moved
// yet, a new one, stays at the bottom. The archived list goes by when its
// lines were archived, the latest first. A live agent whose line is in a team
// (teams, by line) is where the team is in the live list, in the team's
// order, its teammates all together.
func orderAgents(as []agentView, order map[string]map[string]int, teams map[string]string) {
	// key is where an agent goes, compared in turn: placed groups (its
	// line, or its team, in its list) first, by their place, the others by
	// where each first was; then within the group, by its place in the team.
	type key struct {
		unplaced, at, group, unplacedIn, in int
	}
	keys := make(map[string]key, len(as))
	groups := map[string]int{}
	archived := archivedRanks(as)
	for i, a := range as {
		line := cmp.Or(a.Line, a.ID)
		list, at := store.LiveList, line
		if a.ArchivedAt != nil {
			list = store.ArchivedList
		} else if t, ok := teams[line]; ok {
			at = store.TeamLine(t)
		}
		g := list + "\x00" + at
		if _, ok := groups[g]; !ok {
			groups[g] = i
		}
		k := key{group: groups[g], unplacedIn: 1}
		if list == store.ArchivedList {
			k.at = archived[line]
		} else if p, ok := order[list][at]; ok {
			k.at = p
		} else {
			k.unplaced, k.at = 1, k.group
		}
		if at != line {
			if p, ok := order[at][line]; ok {
				k.unplacedIn, k.in = 0, p
			}
		}
		keys[a.ID] = k
	}
	sort.SliceStable(as, func(i, j int) bool {
		ki, kj := keys[as[i].ID], keys[as[j].ID]
		return cmp.Or(
			cmp.Compare(ki.unplaced, kj.unplaced),
			cmp.Compare(ki.at, kj.at),
			cmp.Compare(ki.group, kj.group),
			cmp.Compare(ki.unplacedIn, kj.unplacedIn),
			cmp.Compare(ki.in, kj.in),
		) < 0
	})
}

// archivedRanks are the archived lines' places in their list: the one with
// the session archived last first.
func archivedRanks(as []agentView) map[string]int {
	last := map[string]time.Time{}
	var lines []string
	for _, a := range as {
		if a.ArchivedAt == nil {
			continue
		}
		line := cmp.Or(a.Line, a.ID)
		t, ok := last[line]
		if !ok {
			lines = append(lines, line)
		}
		if !ok || a.ArchivedAt.After(t) {
			last[line] = *a.ArchivedAt
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return last[lines[i]].After(last[lines[j]]) })
	out := make(map[string]int, len(lines))
	for i, l := range lines {
		out[l] = i
	}
	return out
}

// placeNew puts a new agent's line in the live list right after the last
// agent there of its isolation, outside a team as it is. With none, or in a
// team, it stays where a new line goes: at the bottom.
func (m *Manager) placeNew(a store.Agent) error {
	if team, err := m.store.LineTeam(cmp.Or(a.Line, a.ID)); err != nil || team != "" {
		return err
	}
	_, err := m.placeIn(a, func(b agentView) bool { return b.IsolationID == a.IsolationID }, afterLast)
	return err
}

// placeMade puts a new agent another agent made, through the control
// service or as its team's lead, right under its maker in the sidebar,
// after the lines right under the maker of the agents it made before, and
// of theirs: so the maker's agents are in the order it made them, each
// above the ones it made, in whichever isolation each is. With its maker
// not in its list (archived, in a team it is not in, or out of the team it
// is in) it goes where a new agent does, as does one no agent made.
func (m *Manager) placeMade(a store.Agent) error {
	if a.MadeBy == "" && a.MadeVia == "" {
		return m.placeNew(a)
	}
	all, err := m.store.Agents()
	if err != nil {
		return err
	}
	maker, made := madeUnder(all, a)
	if maker != "" {
		ok, err := m.placeIn(a, func(b agentView) bool { return made[cmp.Or(b.Line, b.ID)] }, afterRunOf(maker))
		if ok || err != nil {
			return err
		}
	}
	return m.placeNew(a)
}

// madeUnder is the line of the agent that made a, and the lines of it and
// of every agent made under it: by it, by those, and so on. A lead names
// its line; an agent made through the control service, its maker's ID.
func madeUnder(all []store.Agent, a store.Agent) (string, map[string]bool) {
	lineOf := make(map[string]string, len(all))
	for _, b := range all {
		lineOf[b.ID] = cmp.Or(b.Line, b.ID)
	}
	makerOf := func(b store.Agent) string { return cmp.Or(b.MadeBy, lineOf[b.MadeVia]) }
	maker := makerOf(a)
	if maker == "" {
		return "", nil
	}
	made := map[string]bool{maker: true}
	for grew := true; grew; {
		grew = false
		for _, b := range all {
			if l := cmp.Or(b.Line, b.ID); !made[l] && made[makerOf(b)] {
				made[l], grew = true, true
			}
		}
	}
	return maker, made
}

// placeFork puts a fork's line right under the line of the agent it forks,
// in the live list or, in that one's team, in the team's list. One forked
// from an archived agent goes where a new one does.
func (m *Manager) placeFork(a store.Agent, from store.Agent) error {
	of := cmp.Or(from.Line, from.ID)
	if from.ArchivedAt == nil {
		ok, err := m.placeIn(a, func(b agentView) bool { return cmp.Or(b.Line, b.ID) == of }, afterLast)
		if ok || err != nil {
			return err
		}
	}
	return m.placeNew(a)
}

// placeIn puts a's line in its list, live or its team's, right after the
// row pick picks of the rows of agents under picks; whether there was one.
func (m *Manager) placeIn(a store.Agent, under func(agentView) bool, pick pick) (bool, error) {
	line := cmp.Or(a.Line, a.ID)
	all, err := m.store.Agents()
	if err != nil {
		return false, err
	}
	order, err := m.store.Order()
	if err != nil {
		return false, err
	}
	teams, err := m.store.LineTeams()
	if err != nil {
		return false, err
	}
	lists, err := m.store.Lists()
	if err != nil {
		return false, err
	}
	as := make([]agentView, 0, len(all))
	for _, x := range all {
		as = append(as, agentView{Agent: x})
	}
	sortAgents(as)
	orderAgents(as, order, teams)
	list := store.LiveList
	team, inTeam := teams[line]
	if inTeam {
		list = store.TeamLine(team)
	}
	next, ok := placedAfter(lists[list], as, teams, line, inTeam, under, pick)
	if !ok {
		return false, nil
	}
	return true, m.store.SetOrder(list, next)
}

// A pick is the row a line goes right after, of rows from the top, as
// drawn: its index, or -1 for none. under says which rows are of an agent
// the placing picks.
type pick func(rows []string, under []bool) int

// afterLast picks the last row under.
func afterLast(_ []string, under []bool) int {
	for i := len(under) - 1; i >= 0; i-- {
		if under[i] {
			return i
		}
	}
	return -1
}

// afterRunOf picks row, or the last of the rows under right below it, with
// none of the others between.
func afterRunOf(row string) pick {
	return func(rows []string, under []bool) int {
		i := slices.Index(rows, row)
		if i < 0 {
			return -1
		}
		for i+1 < len(rows) && under[i+1] {
			i++
		}
		return i
	}
}

// placedAfter is the list placed (the live list, or with team the list of
// line's team) with line right after the row pick picks of as's rows, in
// their order, those of an agent under picks marked: in the live list one
// in no team, in a team's one of that team. A row it has not placed yet is
// drawn after the ones it has, as the rows before it are; those are placed
// with it, so they stay where they are drawn.
func placedAfter(placed []string, as []agentView, teams map[string]string, line string, team bool, under func(agentView) bool, pick pick) ([]string, bool) {
	var rows []string
	var marked []bool
	seen := map[string]bool{line: true}
	for _, a := range as {
		if a.ArchivedAt != nil {
			continue
		}
		row := cmp.Or(a.Line, a.ID)
		t, inTeam := teams[row]
		if team {
			if !inTeam || t != teams[line] {
				continue
			}
		} else if inTeam {
			row = store.TeamLine(t)
		}
		if !seen[row] {
			seen[row] = true
			rows = append(rows, row)
			marked = append(marked, false)
		}
		if row != line && (team || !inTeam) && under(a) {
			marked[slices.Index(rows, row)] = true
		}
	}
	last := pick(rows, marked)
	if last < 0 {
		return nil, false
	}
	after := rows[last]
	in := map[string]bool{}
	var next []string
	for _, l := range placed {
		if l == line {
			continue
		}
		in[l] = true
		next = append(next, l)
	}
	if i := slices.Index(next, after); i >= 0 {
		return slices.Insert(next, i+1, line), true
	}
	for _, r := range rows[:last+1] {
		if !in[r] {
			next = append(next, r)
		}
	}
	return append(next, line), true
}
