package judge

import "testing"

const fileIODataDigest = "a665a45920422f9d417e4867efdc4fb8a04a1f3fff1fa07e998e86f7f7a27ae3"

// fileIOJob extends the shared valid traditional job with one data entry and
// per-case file-IO references, so tests only vary the interesting parts.
func fileIOJob(t *testing.T, files []CaseFile, kind string) Job {
	t.Helper()
	job := validJob(ProblemTraditional)
	data := FileEntry{ID: "1f0e8d1c-2222-4bbb-9d5a-0123456789ab", Kind: kind,
		ObjectKey: "problems/p1/data.bin", SHA256: fileIODataDigest, Bytes: 4}
	job.Files = append(job.Files, data)
	job.Tests[0].Files = files
	return job
}

func TestValidateCaseFiles(t *testing.T) {
	id := "1f0e8d1c-2222-4bbb-9d5a-0123456789ab"
	cases := []struct {
		name  string
		files []CaseFile
		kind  string
		valid bool
	}{
		{"read and write entries", []CaseFile{
			{Name: "input.txt", FileID: id, Access: FileAccessRead},
			{Name: "output.txt", FileID: id, Access: FileAccessWrite},
		}, FileData, true},
		{"bad access mode", []CaseFile{
			{Name: "input.txt", FileID: id, Access: "readwrite"},
		}, FileData, false},
		{"name with path separator", []CaseFile{
			{Name: "../escape.txt", FileID: id, Access: FileAccessRead},
		}, FileData, false},
		{"absolute path name", []CaseFile{
			{Name: "/etc/passwd", FileID: id, Access: FileAccessRead},
		}, FileData, false},
		{"dot-relative name", []CaseFile{
			{Name: "./x", FileID: id, Access: FileAccessRead},
		}, FileData, false},
		{"hidden name", []CaseFile{
			{Name: ".secret", FileID: id, Access: FileAccessWrite},
		}, FileData, false},
		{"duplicate name", []CaseFile{
			{Name: "a.txt", FileID: id, Access: FileAccessRead},
			{Name: "a.txt", FileID: id, Access: FileAccessWrite},
		}, FileData, false},
		{"missing table entry", []CaseFile{
			{Name: "a.txt", FileID: "2f0e8d1c-2222-4bbb-9d5a-0123456789ab", Access: FileAccessRead},
		}, FileData, false},
		{"wrong kind on entry", []CaseFile{
			{Name: "a.txt", FileID: id, Access: FileAccessRead},
		}, FileInput, false},
		{"empty name", []CaseFile{
			{Name: "", FileID: id, Access: FileAccessRead},
		}, FileData, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fileIOJob(t, tc.files, tc.kind).Validate()
			if tc.valid && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatalf("expected validation failure")
			}
		})
	}
}

func TestCaseFilesBackwardCompatible(t *testing.T) {
	// Jobs without the reserved field must keep validating unchanged.
	if err := validJob(ProblemTraditional).Validate(); err != nil {
		t.Fatalf("legacy job rejected: %v", err)
	}
}
