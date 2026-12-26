package engine

import (
	"fmt"
	"slices"
	"strings"
)

// Each package produces two reference jobs. Its build waits for the run
// jobs of its dependencies. Its run job also waits for its own build.
// Since the build edge already enforces the run dependencies, the longest
// downstream path can be computed in one reverse topological pass.
func (j *journal) dependencies() func() error {
	full := j.run.FullPlan
	if full == nil {
		full = j.graph
	}
	scores := map[string]int{}
	j.priority = map[string]int{}
	pendingJobs := map[string]bool{}
	var all, available, edges, boosts []string
	for _, pkg := range slices.Backward(full.order) {
		t := full.tasks[pkg]
		origin, name := t.Display()
		reason := t.RequiredBy
		if reason == "" {
			reason = "listed"
		}
		line := name + " " + origin + " " + reason + " " + t.Ignore
		all = append(all, line)
		if t.Ignore != "" {
			continue
		}
		available = append(available, line)
		buildJob, runJob := "build:"+name, "run:"+name
		edges = append(edges, runJob+" "+buildJob)
		if _, ok := j.graph.tasks[pkg]; ok {
			pendingJobs[runJob], pendingJobs[buildJob] = true, true
		}
		prio := j.priority[pkg]
		scores[runJob] = prio
		prio++
		if _, pending := j.graph.tasks[pkg]; pending && packageMatch(j.run.Boost, name) {
			boost := j.run.BoostValue
			if boost == 0 {
				boost = 99
			}
			boosts = append(boosts, fmt.Sprintf("%s %d", buildJob, boost))
			prio = max(prio, boost)
		}
		scores[buildJob] = prio
		j.priority[pkg] = prio
		for _, dep := range t.Deps {
			_, out := full.tasks[dep].Display()
			edges = append(edges, buildJob+" run:"+out)
			j.priority[dep] = max(j.priority[dep], prio+1)
		}
		for _, dep := range t.Runtime {
			if dep != name {
				edges = append(edges, runJob+" run:"+dep)
			}
		}
	}
	// Delay file publication until the saved plan has been validated.
	return func() error {
		slices.Sort(all)
		slices.Sort(available)
		slices.Sort(edges)
		edges = slices.Compact(edges)
		write := func(key string, lines []string) error {
			var data string
			if len(lines) > 0 {
				data = strings.Join(lines, "\n") + "\n"
			}
			return writeAtomic(j.r, ".poudriere."+key+"%", []byte(data))
		}
		for key, lines := range map[string][]string{"all_pkgs": all, "all_pkgs_not_ignored": available, "pkg_deps": edges} {
			if err := write(key, lines); err != nil {
				return err
			}
		}
		reversed := make([]string, 0, len(edges))
		for _, edge := range edges {
			job, dep, _ := strings.Cut(edge, " ")
			reversed = append(reversed, dep+" "+job)
		}
		if !j.run.Dry {
			slices.Sort(boosts)
			if err := write("pkg_deps.ptsort", append(reversed, boosts...)); err != nil {
				return err
			}
			ranking := make([]string, 0, len(scores))
			for job, score := range scores {
				ranking = append(ranking, fmt.Sprintf("%7d %s", score, job))
			}
			slices.Sort(ranking)
			slices.Reverse(ranking)
			if err := write("pkg_deps_priority", ranking); err != nil {
				return err
			}
		}
		slices.Sort(reversed)
		if err := j.graphFiles(reversed, "pkg_deps.dot", "pkg_pool"); err != nil {
			return err
		}
		// Cached dependency run jobs still satisfy edges from pending builds.
		trimmed := slices.DeleteFunc(reversed, func(edge string) bool {
			_, job, _ := strings.Cut(edge, " ")
			return !pendingJobs[job]
		})
		return j.graphFiles(trimmed, "pkg_deps_trimmed.dot", "pkg_deps_trimmed")
	}
}

// Project the in-memory graph onto the line-oriented inventories consumed
// by debugging tools. No spool directories or files per edge are needed.
func (j *journal) graphFiles(edges []string, dotName, poolName string) error {
	var dot, pool strings.Builder
	dot.WriteString("digraph Q {\n")
	pool.WriteString("deps\nrdeps\n")
	dirs := map[string]bool{}
	entry := func(dir, node string) string {
		_, pkg, _ := strings.Cut(node, ":")
		if pkg == "" {
			return dir
		}
		bucket := dir + "/" + pkg[:1]
		path := bucket + "/" + node
		for _, name := range []string{bucket, path} {
			if !dirs[name] {
				dirs[name] = true
				pool.WriteString(name + "\n")
			}
		}
		return path
	}
	for _, edge := range edges {
		dep, job, _ := strings.Cut(edge, " ")
		fmt.Fprintf(&dot, "\t%q -> %q;\n", job, dep)
		deps := entry("deps", job)
		entry("deps", dep)
		rdeps := entry("rdeps", dep)
		pool.WriteString(deps + "/" + dep + "\n")
		pool.WriteString(rdeps + "/" + job + "\n")
	}
	dot.WriteString("}\n")
	if err := writeAtomic(j.r, ".poudriere."+dotName+"%", []byte(dot.String())); err != nil {
		return err
	}
	return writeAtomic(j.r, ".poudriere."+poolName+"%", []byte(pool.String()))
}
