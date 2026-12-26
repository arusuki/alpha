package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

type sample struct {
	record
	funcs map[string]*function
}

func extractSample(t *testing.T, code string) sample {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.Mkdir("demo", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("demo/test.go", []byte("package demo\n"+code), 0o600); err != nil {
		t.Fatal(err)
	}
	records, err := scan([]string{"demo/test.go"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(records[0])
	if err != nil {
		t.Fatal(err)
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	out := sample{r, map[string]*function{}}
	for _, f := range r.Functions {
		out.funcs[strings.TrimPrefix(f.Name, "demo.")] = f
	}
	return out
}

func TestProcessProvenance(t *testing.T) {
	r := extractSample(t, `
import e "os/exec"
type local struct{}
func (local) Run(){}
func run(path string){
 first,second:=e.Command("docker"),e.CommandContext(nil,path)
 alias:=second
 first.Start()
 first.Wait()
 alias.CombinedOutput()
 e.Command("/bin/ssh").Run()
 e.Command("ssh-keygen").Output()
 e.Command("idle")
 go first.Run()
 local{}.Run()
}
func mutable(){
 c:=e.Command("old")
 c=e.Command("new")
 c.Run()
}
`)
	effects := r.funcs["run"].Network
	var names []string
	for _, x := range effects {
		names = append(names, x.Exec)
	}
	if !slices.Equal(names, []string{"docker", "docker", "*", "", "ssh-keygen"}) || !effects[3].SSH || effects[4].SSH {
		t.Fatalf("execution facts %+v", effects)
	}
	if got := r.funcs["mutable"].Network; len(got) > 0 {
		t.Fatalf("mutable command %+v", got)
	}
}

func TestFileEffectsAndMethodGuards(t *testing.T) {
	r := extractSample(t, `
import ("net/http"; fs "os")
func dispatch(r *http.Request) {
 p,m:=r.URL.Path,r.Method
 if p!="/api/doc" {return}
 switch m{
 case http.MethodGet,http.MethodHead:
  fs.Rename("a","b")
 case "PUT": fs.OpenFile("out",fs.O_CREATE|(fs.O_WRONLY|fs.O_APPEND),0)
 default: fs.WriteFile("x",nil,0)
 }
 fs.OpenFile("lock",fs.O_RDWR|fs.O_CREATE,0)
 fs.OpenFile("lock",fs.O_RDWR &^ fs.O_TRUNC,0)
}
func deny(r *http.Request)(int,any,error){
 if r.URL.Path!="/api/items"||r.Method!="GET"{return 404,nil,nil}
 fs.Create("x")
 return 200,nil,nil
}
`)
	writes := r.funcs["dispatch"].FSWrites
	if len(writes) != 3 || writes[0].Text != "os.Rename" || !slices.Equal(writes[0].Guards, []routeKey{{"/api/doc", "GET"}, {"/api/doc", "HEAD"}}) {
		t.Fatalf("writes %+v", writes)
	}
	if !slices.Equal(writes[1].Guards, []routeKey{{"/api/doc", "PUT"}}) {
		t.Fatalf("PUT %+v", writes[1])
	}
	if len(writes[2].Guards) != 6 {
		t.Fatalf("default %+v", writes[2])
	}
	if got := r.funcs["deny"].FSWrites[0].Guards; !slices.Equal(got, []routeKey{{"/api/items", "GET"}}) {
		t.Fatalf("after guard %+v", got)
	}
}

func TestSitesCallbacksAndTimers(t *testing.T) {
	r := extractSample(t, `
import ("net/http"; "time"; "sync")
func work(){}
func serve(r *http.Request,fn func(), flag bool){
 m:=r.Method
 if r.URL.Path=="/api/item"{
  if flag {m:="POST"; _=m}
  if m=="GET"{work();fn();http.Get("a")}else if m=="PUT"{work();http.Post("b","",nil)}
 }
}
func setup(){
 time.AfterFunc(1,work)
 time.AfterFunc(1,func(){work()})
 var wg sync.WaitGroup
 wg.Go(func(){work()}); wg.Wait()
}
`)
	f := r.funcs["serve"]
	if len(f.Calls) != 2 || f.Calls[0].Line != f.Calls[1].Line || f.Calls[0].Column >= f.Calls[1].Column {
		t.Fatalf("calls %+v", f.Calls)
	}
	want := []routeKey{{"/api/item", "GET"}}
	for _, x := range []site{f.Calls[0].site, f.Dynamic[0].site, f.Dynamic[0].Arguments.site, f.Network[0].site} {
		if !slices.Equal(x.Guards, want) || x.Column <= 0 {
			t.Errorf("GET context %+v", x)
		}
	}
	if !slices.Equal(f.Network[1].Guards, []routeKey{{"/api/item", "PUT"}}) {
		t.Errorf("PUT %+v", f.Network[1])
	}
	calls := r.funcs["setup"].Calls
	if len(calls) != 3 || !calls[0].Spawn || !calls[1].Spawn || calls[2].Spawn || calls[0].Target != "demo.work" || calls[1].Target != "demo.setup#go" {
		t.Fatalf("timer %+v", calls)
	}
}

func TestRegistrationAndPredicate(t *testing.T) {
	r := extractSample(t, `
import ("net/http"; "os")
func filter(r *http.Request)bool{
 // archcheck:external GET /api/items
 if r.Method=="GET"&&r.URL.Path=="/api/items"{return true}
 return false
}
func setup(){
 http.HandleFunc("GET /api/item",serve)
 http.HandleFunc("HEAD /api/item",func(w http.ResponseWriter,r *http.Request){os.Create("a")})
}
func serve(w http.ResponseWriter,r *http.Request){os.Remove("file")}
// archcheck:external HEAD /api/item
`)
	if len(r.funcs["filter"].Endpoints) > 0 || len(r.External) != 2 || r.External[0].Function != "demo.filter" || r.External[1].Function != "" {
		t.Fatalf("predicate or hints %+v", r.External)
	}
	for i, m := range []string{"GET", "HEAD"} {
		ep := r.funcs["setup"].Endpoints[i]
		f := r.funcs[strings.TrimPrefix(ep.Target, "demo.")]
		if f == nil || !slices.Equal(f.FSWrites[0].Guards, []routeKey{{"/api/item", m}}) {
			t.Fatalf("registration %+v", ep)
		}
	}
}

func TestHandoffCases(t *testing.T) {
	r := extractSample(t, `
import "net/http"
const (fast=iota; slow; other)
type queue struct{jobs chan task; unrelated chan task}
type task struct{action int; reply chan error}
func (q *queue) submit(r *http.Request,j task)error{
 if r.Method!="POST"{return nil}
 select{case q.jobs<-j:case <-r.Context().Done():return nil}
 return <-j.reply
}
func (q *queue) loop(){
 j:=<-q.jobs
 err:=j.apply()
 if j.reply!=nil{j.reply<-err}
}
func (q *queue) push(){
 q.jobs<-task{action:fast,reply:make(chan error)}
 q.unrelated<-task{action:slow}
 select{case q.jobs<-task{action:slow}:}
 q.jobs<-task{action:other,reply:nil}
}
func run(){}
func (t task) apply()error{
 switch t.action{case fast:run();case slow,other:http.Get("x")}
 return nil
}
`)
	const queue = "demo.queue.jobs"
	const field = "demo.task.action"
	w := r.funcs["queue.submit"].Waits
	if len(w) != 1 || w[0].Queue != queue || w[0].Consumer != "demo.queue.loop" || w[0].Reply != "demo.task.reply" || w[0].Guards[0].Method != "POST" {
		t.Fatalf("wait %+v", w)
	}
	sends := r.funcs["queue.push"].AsyncSends
	if len(sends) != 2 || sends[0].Queue != queue || sends[0].Field != field || sends[0].Value != "1" || sends[1].Value != "2" {
		t.Fatalf("sends %+v", sends)
	}
	f := r.funcs["task.apply"]
	if !slices.Equal(f.Network[0].Cases, []caseGuard{{field, "1"}, {field, "2"}}) || !slices.Equal(f.Calls[0].Cases, []caseGuard{{field, "0"}}) {
		t.Fatalf("branch facts %+v %+v", f.Network, f.Calls)
	}
}

func TestSQLExecutionAndMigration(t *testing.T) {
	r := extractSample(t, `
import ("database/sql";"net/http";"fmt"; _ "embed")
//go:embed base.sql
var base string
//go:embed tail.sql
var tail string
//go:embed other.sql
var other string
func run(tx *sql.Tx, r *http.Request) {
 q:="UPDATE jobs SET status=?"
 spare:="UPDATE jobs SET touched=1"
 if r.Method=="PUT"{tx.Exec(q,"done")}; if r.Method=="GET"{tx.ExecContext(nil,q,"new")}
 _=spare
}
func migrate(tx *sql.Tx,role int){
 var ddl string
 switch role{case 1:ddl=base;case 2:ddl=tail}
 tx.Exec(ddl+";")
 tx.Query("PRAGMA foreign_key_check")
 tx.Exec(fmt.Sprintf("PRAGMA user_version=%d",1))
}
func initialize(tx *sql.Tx){
 _=other
 tx.Exec("PRAGMA user_version=1")
}
`)
	sql := r.funcs["run"].SQL
	if len(sql) != 2 || len(sql[0].Executions) != 2 || len(sql[1].Executions) != 0 {
		t.Fatalf("sql %+v", sql)
	}
	a, b := sql[0].Executions[0], sql[0].Executions[1]
	if a.Line <= sql[0].Line || a.Column >= b.Column || a.Guards[0].Method != "PUT" || b.Guards[0].Method != "GET" {
		t.Fatalf("positions %+v", sql[0])
	}
	m, init := r.funcs["migrate"], r.funcs["initialize"]
	if !m.Migration || init.Migration || len(init.EmbeddedFiles) > 0 || len(m.EmbeddedFiles) != 2 || m.EmbeddedFiles[0].Text != "demo/base.sql" || m.EmbeddedFiles[1].Text != "demo/tail.sql" {
		t.Fatalf("migration %+v initialization %+v", m, init)
	}
}

func TestOwnership(t *testing.T) {
	r := extractSample(t, `
import "net/http"
type core struct{n int}
type Owner struct{*core; n int}
type other struct{}
type request struct{handler *Owner; r *http.Request}
type retained struct{handler *Owner}
type store struct{items map[string][]*retained}
type mixed struct{a *Owner; b *other}
func (h *Owner) run(r *http.Request){
 _=request{h,r};_=retained{h};_=mixed{h,nil}
}
func (h *Owner) secret(){}
func (h *Owner) Public(){}
func (q request) serve(){ q.handler.n++; q.handler.secret() }
func apply(h *Owner){h.n++;h.n++;h.secret();h.Public()}
func local(){h:=&Owner{};h.n++;h.secret()}
`)
	if len(r.Embedded) != 1 || r.Embedded[0].Inner != "demo.core" || len(r.ShellOf) != 1 || r.ShellOf[0].Shell != "demo.request" {
		t.Fatalf("types %+v %+v", r.Embedded, r.ShellOf)
	}
	for _, n := range []string{"apply", "request.serve"} {
		f := r.funcs[n]
		if !slices.Equal(f.ParamOwners, []string{"demo.Owner"}) || len(f.MethodCalls) != 1 || f.MethodCalls[0].Method != "secret" {
			t.Errorf("owners %+v", f)
		}
	}
	if f := r.funcs["local"]; len(f.ParamOwners) != 0 || len(f.MethodCalls) != 0 || len(f.Fields) == 0 {
		t.Errorf("local %+v", f)
	}
}

func TestRouteScopeAndDetachedCallbacks(t *testing.T) {
	r := extractSample(t, `
import("net/http";"time";"os";"database/sql")
func tx(fn func(*sql.Tx)){fn(nil)}
func observer(t *sql.Tx){}
func serve(r *http.Request){
 if r.URL.Path!="/api/dispatch"{return}
 if r.Method=="GET"||r.Method=="PUT"{
  tx(observer)
  tx(func(t *sql.Tx){if r.Method=="PUT"{os.Create("x")}})
  time.AfterFunc(1,func(){os.Create("y")})
 }
}
`)
	f := r.funcs["serve"]
	if len(f.Dynamic) != 1 || !slices.Equal(f.Dynamic[0].Guards, []routeKey{{"/api/dispatch", "GET"}, {"/api/dispatch", "PUT"}}) {
		t.Fatalf("transaction %+v", f.Dynamic)
	}
	if !slices.Equal(f.FSWrites[0].Guards, []routeKey{{"/api/dispatch", "PUT"}}) {
		t.Fatalf("inline transaction %+v", f.FSWrites)
	}
	if len(r.funcs["serve#go"].FSWrites[0].Guards) > 0 {
		t.Fatal("timer body inherited GET call site")
	}
}

func TestQueueVariableUsesMatchingReply(t *testing.T) {
	r := extractSample(t, `
type task struct{action string; reply chan int}
type pool struct{jobs chan task}
func(t task)run()int{return 1}
func(p *pool)submit(j task)int{p.jobs<-j;return <-j.reply}
func(p *pool)consume(){j:=<-p.jobs;j.reply<-j.run()}
func(p *pool)push(){
 ignored:=task{action:"sync"}
 ignored.reply=make(chan int)
 p.jobs<-ignored
 loose:=task{action:"async"}
 p.jobs<-loose
}
`)
	sends := r.funcs["pool.push"].AsyncSends
	if len(sends) != 1 || sends[0].Value != "async" {
		t.Fatalf("async jobs %+v", sends)
	}
}
