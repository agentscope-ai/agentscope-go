package lsp

import "testing"

// Windows paths must convert to file URIs correctly on every platform: three
// slashes and forward slashes for drive paths, host authority for UNC. The
// pure absPathURI helper lets these cases run on POSIX CI too.
func TestAbsPathURIWindowsDrive(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{`C:\Users\dev\main.go`, "file:///C:/Users/dev/main.go"},
		{`C:/Users/dev/main.go`, "file:///C:/Users/dev/main.go"},
		{`c:\Users\dev\main.go`, "file:///c:/Users/dev/main.go"},
		{`C:\My Projects\a b.go`, "file:///C:/My%20Projects/a%20b.go"},
		{`D:\repo\util.go`, "file:///D:/repo/util.go"},
		{`C:\a/b\c.go`, "file:///C:/a/b/c.go"},
	}
	for _, tc := range cases {
		if got := absPathURI(tc.path); got != tc.want {
			t.Errorf("absPathURI(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestAbsPathURIWindowsUNC(t *testing.T) {
	got := absPathURI(`\\server\share\main.go`)
	want := "file://server/share/main.go"
	if got != want {
		t.Fatalf("absPathURI UNC = %q, want %q", got, want)
	}
}

func TestAbsPathURIPosix(t *testing.T) {
	if got := absPathURI("/tmp/x/main.go"); got != "file:///tmp/x/main.go" {
		t.Fatalf("posix path = %q", got)
	}
	// A backslash is a legal POSIX filename character and must stay escaped,
	// not be treated as a Windows separator.
	if got := absPathURI(`/tmp/a\b.go`); got != "file:///tmp/a%5Cb.go" {
		t.Fatalf("posix backslash path = %q", got)
	}
}

func TestURIToFileWindowsDrive(t *testing.T) {
	if got := uriToFile("file:///C:/Users/dev/main.go"); got != "C:/Users/dev/main.go" {
		t.Fatalf("uriToFile drive URI = %q, want C:/Users/dev/main.go", got)
	}
	if got := uriToFile("file:///tmp/main.go"); got != "/tmp/main.go" {
		t.Fatalf("uriToFile posix URI = %q", got)
	}
	// A POSIX directory literally named "c:" is ambiguous; the drive
	// interpretation wins (pinned deliberately, matching editor behavior).
	if got := uriToFile("file:///c:/foo"); got != "c:/foo" {
		t.Fatalf("uriToFile ambiguous posix URI = %q, want c:/foo", got)
	}
}

func TestURIToFileUNC(t *testing.T) {
	if got := uriToFile("file://server/share/main.go"); got != `\\server\share\main.go` {
		t.Fatalf("uriToFile UNC = %q, want \\\\server\\share\\main.go", got)
	}
	if got := uriToFile("file://localhost/tmp/main.go"); got != "/tmp/main.go" {
		t.Fatalf("uriToFile localhost = %q, want /tmp/main.go", got)
	}
	if got := uriToFile("file://LOCALHOST/tmp/main.go"); got != "/tmp/main.go" {
		t.Fatalf("uriToFile LOCALHOST = %q, want /tmp/main.go (hosts are case-insensitive)", got)
	}
}

func TestFileURIRoundTripWindows(t *testing.T) {
	uri := absPathURI(`C:\Users\dev\main.go`)
	if got := uriToFile(uri); got != "C:/Users/dev/main.go" {
		t.Fatalf("round trip = %q (uri %q)", got, uri)
	}
	unc := absPathURI(`\\server\share\main.go`)
	if got := uriToFile(unc); got != `\\server\share\main.go` {
		t.Fatalf("UNC round trip = %q (uri %q)", got, unc)
	}
}

// TestFileURIDetectsWindowsBeforeAbs pins that Windows-shaped inputs are
// recognized before filepath.Abs can prepend a POSIX working directory.
func TestFileURIDetectsWindowsBeforeAbs(t *testing.T) {
	if got := fileURI(`C:\Users\dev\main.go`); got != "file:///C:/Users/dev/main.go" {
		t.Fatalf("fileURI Windows input = %q", got)
	}
	if got := fileURI(`\\server\share\main.go`); got != "file://server/share/main.go" {
		t.Fatalf("fileURI UNC input = %q", got)
	}
}
