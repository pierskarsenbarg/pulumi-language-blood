package codegen

import (
	"strings"
	"testing"
)

func TestNames(t *testing.T) {
	for in, want := range map[string]string{
		"bucketName": "bucket_name", "URL": "url", "someURLValue": "some_url_value", "vpcId2": "vpc_id2", "a-b.c/d": "a_b_c_d",
		"type": "type_", "": "value", "2fa": "n2fa", "pulumi": "pulumi_",
	} {
		if got := snake(in); got != want {
			t.Errorf("snake(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"bucket": "Bucket", "my-res.v1": "MyResV1", "Option": "Option_", "String": "String_", "3d": "N3d",
	} {
		if got := pascal(in); got != want {
			t.Errorf("pascal(%q) = %q, want %q", in, got, want)
		}
	}
	if got := PackageName("aws-native"); got != "pulumi_aws_native" {
		t.Errorf("PackageName = %q", got)
	}
}

func TestScopeKeepsNamesApart(t *testing.T) {
	s := scope{}
	got := []string{s.take("a", "_"), s.take("a", "_"), s.take("a", "_")}
	if got[0] != "a" || got[1] != "a_" || got[2] != "a_2" {
		t.Errorf("take gave %v", got)
	}
}

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		`a"b\c`: `"a\"b\\c"`, "${x}": `"$${x}"`, "\t\n\r": `"\t\n\r"`, "\x00\x1b": `"\u{0}\u{1b}"`, "é👋": `"é👋"`,
	} {
		if got := text(in); got != want {
			t.Errorf("text(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestAddDependency(t *testing.T) {
	once, err := AddDependency(appManifest([]string{"pulumi"}), "pulumi_random")
	if err != nil {
		t.Fatal(err)
	}
	if want := appManifest([]string{"pulumi_random", "pulumi"}); once != want {
		t.Errorf("got\n%s\nwant\n%s", once, want)
	}
	if twice, _ := AddDependency(once, "pulumi_random"); twice != once {
		t.Error("adding a dependency twice changed the manifest")
	}
	if _, err := AddDependency("Package { name: \"app\" }", "x"); err == nil {
		t.Error("expected an error for a manifest without deps")
	}
}

func TestLongNamesFit(t *testing.T) {
	long := strings.Repeat("Statement", 20)
	s := scope{}
	a, b := s.take(long+"A", "_"), s.take(long+"B", "_")
	if a == b || len(a) > 128 || len(b) > 128 {
		t.Errorf("got %q and %q", a, b)
	}
	if s := strings.Repeat("a", 120); shorten(s) != s {
		t.Error("shortened a name that fits")
	}
}
