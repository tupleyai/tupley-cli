package config

import (
	"runtime"
	"testing"
)

func TestResolveRoot(t *testing.T) {
	flag, flagURL := Root{Root: "/flag"}, "file:///flag"
	if runtime.GOOS == "windows" {
		flag, flagURL = Root{Root: `C:\flag`}, "file:///C:/flag"
	}
	ws := Workspace{Root: Root{Root: "s3://ws", Endpoint: "https://ws", Region: "r"}}
	g := Global{Root: Root{Root: "s3://global"}}
	for _, c := range []struct {
		name  string
		flag  Root
		env   string
		ws    Workspace
		g     Global
		token bool
		want  Root
	}{
		{"flag wins", flag, "s3://env", ws, g, true, Root{Root: flagURL}},
		{"env beats config", Root{}, "s3://env", ws, g, true, Root{Root: "s3://env"}},
		{"env naming the workspace root keeps its endpoint", Root{}, "s3://ws", ws, g, false, ws.Root},
		{"workspace beats global", Root{}, "", ws, g, false, ws.Root},
		{"global", Root{}, "", Workspace{}, g, true, g.Root},
		{"token means cloud", Root{}, "", Workspace{}, Global{}, true, Root{Root: CloudRoot}},
		{"endpoint flag", Root{Endpoint: "https://x"}, "", ws, g, false, Root{"s3://ws", "https://x", "r"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("TUPLEY_ROOT", c.env)
			t.Setenv("AWS_ENDPOINT_URL", "")
			t.Setenv("AWS_ENDPOINT_URL_S3", "")
			got, err := ResolveRoot(c.flag, c.ws, c.g, c.token)
			if err != nil || got != c.want {
				t.Errorf("got %+v %v, want %+v", got, err, c.want)
			}
		})
	}
	t.Setenv("TUPLEY_ROOT", "")
	if _, err := ResolveRoot(Root{}, Workspace{}, Global{}, false); err == nil {
		t.Error("nothing configured, no error")
	}
}
