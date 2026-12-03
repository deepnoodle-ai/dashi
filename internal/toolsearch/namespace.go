package toolsearch

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/internal/toolname"
	"github.com/deepnoodle-ai/dashi/tool"
)

// AutomaticDescriptionLimit is the most characters an automatic namespace
// description holds.
const AutomaticDescriptionLimit = 500

// AutomaticDescription describes a namespace that has no description of its
// own: "name: short description" for each tool, in order, joined by "; ".
// Past AutomaticDescriptionLimit characters it is cut at an entry boundary
// and ends "; and N more.".
func AutomaticDescription(defs []tool.Definition) string {
	entries := make([]string, len(defs))
	for i, d := range defs {
		entries[i] = d.Name
		if short := strings.TrimRight(ShortDescription(d.Description), "."); short != "" {
			entries[i] += ": " + short
		}
	}
	if s := strings.Join(entries, "; ") + "."; utf8.RuneCountInString(s) <= AutomaticDescriptionLimit {
		return s
	}
	for k := len(entries) - 1; k >= 0; k-- {
		s := fmt.Sprintf("%s; and %d more.", strings.Join(entries[:k], "; "), len(entries)-k)
		if k == 0 {
			s = fmt.Sprintf("%d tools.", len(entries))
		}
		if utf8.RuneCountInString(s) <= AutomaticDescriptionLimit {
			return s
		}
	}
	return ""
}

// Namespaces returns a copy of defs ready for a provider that sends
// namespaces. Only deferred tools are grouped: every other tool loses its
// namespace. Each name is sanitized first, like an MCP tool name: letters,
// digits, "_", and "-" stay, anything else becomes "_", and the name is cut
// to toolname.MaxLen. Tools with one sanitized name form one namespace; the
// first nonempty description wins, and merged names the namespaces that had
// two different nonempty descriptions. An empty description becomes the
// automatic description of the namespace's tools. A namespace named like a
// tool in defs gets "_tools" appended (then "_tools2", and so on), since
// OpenAI gives a deferred tool outside any namespace a namespace equal to
// its own name. Calling it again on its result changes nothing. Without a
// namespaced deferred tool it returns defs.
func Namespaces(defs []tool.Definition) (out []tool.Definition, merged []string) {
	grouped := func(d tool.Definition) bool { return d.DeferLoading && d.Namespace.Name != "" }
	stray := func(d tool.Definition) bool { return !d.DeferLoading && d.Namespace != (tool.Namespace{}) }
	if !slices.ContainsFunc(defs, grouped) && !slices.ContainsFunc(defs, stray) {
		return defs, nil
	}
	names := map[string]bool{}
	for _, d := range defs {
		names[d.Name] = true
	}
	var order []string
	members := map[string][]tool.Definition{}
	description := map[string]string{}
	for _, d := range defs {
		if !grouped(d) {
			continue
		}
		ns := wireName(d.Namespace.Name)
		if _, ok := members[ns]; !ok {
			order = append(order, ns)
		}
		members[ns] = append(members[ns], d)
		switch desc := d.Namespace.Description; {
		case desc == "":
		case description[ns] == "":
			description[ns] = desc
		case description[ns] != desc && !slices.Contains(merged, ns):
			merged = append(merged, ns)
		}
	}
	wire := map[string]tool.Namespace{}
	taken := map[string]bool{}
	for _, ns := range order {
		name := ns
		for i := 1; names[name] || taken[name]; i++ {
			suffix := "_tools"
			if i > 1 {
				suffix += fmt.Sprint(i)
			}
			name = toolname.Cut(ns, toolname.MaxLen-len(suffix)) + suffix
		}
		taken[name] = true
		desc := description[ns]
		if desc == "" {
			desc = AutomaticDescription(members[ns])
		}
		wire[ns] = tool.Namespace{Name: name, Description: desc}
	}
	out = slices.Clone(defs)
	for i, d := range out {
		if grouped(d) {
			out[i].Namespace = wire[wireName(d.Namespace.Name)]
		} else {
			out[i].Namespace = tool.Namespace{}
		}
	}
	return out, merged
}

// wireName is the namespace name a provider accepts: name sanitized and cut
// to toolname.MaxLen.
func wireName(name string) string {
	return toolname.Cut(toolname.Sanitize(name), toolname.MaxLen)
}
