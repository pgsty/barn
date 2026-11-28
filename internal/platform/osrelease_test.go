package platform

import "testing"

func TestLinuxDistroFamily(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"ubuntu", "ID=ubuntu\nID_LIKE=debian\n", "debian"},
		{"debian", "ID=debian\n", "debian"},
		{"fedora", "ID=fedora\n", "fedora"},
		{"rocky", "ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", "rhel"},
		{"oracle-ol", "ID=\"ol\"\nNAME=\"Oracle Linux Server\"\n", "rhel"},
		{"oracle-word", "ID=oracle\n", "rhel"},
		{"comment-ignored", "# ubuntu comment\nHOME_URL=\"https://debian.org\"\nID=arch\n", ""},
		{"unknown", "ID=unknown\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LinuxDistroFamily([]byte(tc.content)); got != tc.want {
				t.Fatalf("LinuxDistroFamily(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}
