package chromiumflags

import "testing"

func TestUserDataDir(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  string
	}{{nil, DefaultUserDataDir}, {[]string{"--user-data-dir=/a", "-user-data-dir=/b/./c", "--", "--user-data-dir=/other"}, "/b/./c"}, {[]string{"--user-data-dir"}, ""}} {
		if got := UserDataDir(tc.flags); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.flags, got, tc.want)
		}
	}
}
