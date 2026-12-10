package migration

import (
	"slices"
	"strings"
	"testing"
)

func TestSequenceList(t *testing.T) {
	roundTrip := []struct {
		seqs []int
		text string
	}{
		{[]int{1}, "1"},
		{[]int{1, 2}, "1-2"},
		{[]int{1, 2, 4, 5, 6, 9}, "1-2,4-6,9"},
		{[]int{58, 59, 60}, "58-60"},
	}
	for _, tc := range roundTrip {
		t.Run(tc.text, func(t *testing.T) {
			if got := FormatSequenceList(tc.seqs); got != tc.text {
				t.Errorf("Format(%v) = %q, want %q", tc.seqs, got, tc.text)
			}
			got, err := ParseSequenceList(tc.text)
			if err != nil || !slices.Equal(got, tc.seqs) {
				t.Errorf("Parse(%q) = %v, %v; want %v", tc.text, got, err, tc.seqs)
			}
		})
	}

	// One spelling per list: anything Format would not write is refused.
	for _, bad := range []string{"", "0", "a", "2,1", "1,2", "1-2,3", "3-1", "1-1", "1,,2", "-1", "1-"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			if got, err := ParseSequenceList(bad); err == nil {
				t.Errorf("Parse(%q) = %v, want an error", bad, got)
			}
		})
	}
}

func TestParseMigrationReplaces(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		header  string
		want    []int
		wantErr bool
	}{
		{"neither", "sequence=3 name=x schema_major=1", nil, false},
		{"both", "sequence=5 name=baseline schema_major=1 replaces=1-2,4 replaces_hash=" + hash, []int{1, 2, 4}, false},
		{"list only", "sequence=5 name=baseline schema_major=1 replaces=1-4", nil, true},
		{"hash only", "sequence=5 name=baseline schema_major=1 replaces_hash=" + hash, nil, true},
		{"short hash", "sequence=5 name=baseline schema_major=1 replaces=1-4 replaces_hash=abc", nil, true},
		{"bad list", "sequence=5 name=baseline schema_major=1 replaces=4,1 replaces_hash=" + hash, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, gotHash, err := ParseReplaces([]byte("-- @migration " + tc.header + "\nSELECT 1;\n"))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("replaces = %v, want %v", got, tc.want)
			}
			if tc.want != nil && gotHash != hash {
				t.Errorf("hash = %q", gotHash)
			}
		})
	}
}

func TestReplacesHash(t *testing.T) {
	sums := map[int]string{1: "a", 2: "b", 4: "d"}
	a := ReplacesHash(sums, []int{1, 2, 4})
	if b := ReplacesHash(sums, []int{4, 1, 2}); a != b {
		t.Error("hash depends on input order")
	}
	if a == ReplacesHash(map[int]string{1: "a", 2: "b", 4: "x"}, []int{1, 2, 4}) {
		t.Error("a changed checksum did not change the hash")
	}
}

func TestThrough(t *testing.T) {
	reg := &Registry{}
	for _, seq := range []int{1, 2, 4, 5} {
		reg.Register(Migration{Sequence: seq})
	}
	var got []int
	for _, m := range reg.Through(4).All() {
		got = append(got, m.Sequence)
	}
	if !slices.Equal(got, []int{1, 2, 4}) {
		t.Errorf("Through(4) = %v", got)
	}
	if len(reg.All()) != 4 {
		t.Error("Through mutated the source registry")
	}
}

func TestParseMigrationCarriesReplaces(t *testing.T) {
	hash := strings.Repeat("cd", 32)
	m, err := Parse([]byte("-- @migration sequence=5 name=baseline schema_major=1 replaces=1-2,4 replaces_hash=" + hash + " tables=t\n-- @rollback: not-possible\nCREATE TABLE t (id int);\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsBaseline() || !slices.Equal(m.Replaces, []int{1, 2, 4}) || m.ReplacesHash != hash {
		t.Errorf("parsed %+v", m)
	}
}
