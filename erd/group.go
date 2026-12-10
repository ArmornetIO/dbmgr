package erd

// Grouper is the host's subject-area map for the diagram. Groups are
// presentation, so ERDs are built and decoded without them and grouped at
// render time: a host that changes its map relabels old captures too.
type Grouper interface {
	GroupFor(table string) string
	// Group is the presentation metadata for a key GroupFor returned.
	Group(key string) Group
}

// defaultGrouper files everything under one visible bucket.
type defaultGrouper struct{}

func (defaultGrouper) GroupFor(string) string { return "other" }

func (defaultGrouper) Group(key string) Group {
	return Group{Label: "Unclaimed", Color: "#64748B"}
}

// ApplyGroups sets every table's group and rebuilds Groups; nil uses one
// "other" bucket.
func (e *ERD) ApplyGroups(g Grouper) {
	if g == nil {
		g = defaultGrouper{}
	}
	e.Groups = make(map[string]Group)
	for i := range e.Tables {
		key := g.GroupFor(e.Tables[i].Name)
		e.Tables[i].Group = key
		e.Groups[key] = g.Group(key)
	}
}
