package ipc

import (
	"strings"
	"testing"

	"github.com/erickgnclvs/moomux/internal/config"
	"github.com/erickgnclvs/moomux/internal/userscript"
)

type fakeAdmin struct {
	renamed [2]string
	written map[string][]byte
}

func (f *fakeAdmin) RenameProject(o, n string) error { f.renamed = [2]string{o, n}; return nil }
func (f *fakeAdmin) Userscripts(p string) ([]userscript.Script, error) {
	return []userscript.Script{{Project: p, Event: "worktree-create", Name: "a.sh", Executable: true, Size: 3}}, nil
}
func (f *fakeAdmin) ReadUserscript(p, e, n string) ([]byte, error) {
	return f.written[p+"/"+e+"/"+n], nil
}
func (f *fakeAdmin) WriteUserscript(p, e, n string, d []byte) error {
	f.written[p+"/"+e+"/"+n] = d
	return nil
}
func (f *fakeAdmin) DeleteUserscript(p, e, n string) error {
	delete(f.written, p+"/"+e+"/"+n)
	return nil
}

// The project admin methods reach their backend with the wire's field names,
// and a server without one says so instead of "unknown method", which is
// what tells a client the core is too old.
func TestProjectAdminMethods(t *testing.T) {
	b := &fakeBackend{}
	cfg := &config.Config{Projects: map[string]config.Project{"demo": {Repo: "/r"}}}
	admin := &fakeAdmin{written: map[string][]byte{}}
	c, _ := serve(t, &Server{Backend: b, Config: snapshotter(b, cfg), Projects: admin})

	r, err := c.call("RenameProject", Args{Name: "demo", NewName: "fresh"})
	if err != nil || admin.renamed != [2]string{"demo", "fresh"} || r.Cfg == nil {
		t.Fatalf("RenameProject = %+v, %v, renamed %v", r, err, admin.renamed)
	}
	args := Args{Project: "demo", Event: "worktree-create", Name: "a.sh", Data: []byte("#!/bin/sh\n")}
	if _, err := c.call("WriteUserscript", args); err != nil {
		t.Fatal(err)
	}
	if r, err := c.call("ReadUserscript", args); err != nil || string(r.Data) != "#!/bin/sh\n" {
		t.Fatalf("ReadUserscript = %q, %v", r.Data, err)
	}
	if r, err := c.call("ListUserscripts", Args{Project: "demo"}); err != nil || len(r.Userscripts) != 1 || r.Userscripts[0].Project != "demo" {
		t.Fatalf("ListUserscripts = %+v, %v", r.Userscripts, err)
	}
	if _, err := c.call("DeleteUserscript", args); err != nil || len(admin.written) != 0 {
		t.Fatalf("DeleteUserscript = %v, left %v", err, admin.written)
	}

	bare, _ := serve(t, &Server{Backend: b})
	if _, err := bare.call("ListUserscripts", Args{}); err == nil || strings.Contains(err.Error(), "unknown method") {
		t.Fatalf("server without admin = %v", err)
	}
}
