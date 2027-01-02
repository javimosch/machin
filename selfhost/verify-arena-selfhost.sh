#!/usr/bin/env bash
# Oracle-diff gate for the SELF-HOSTED arena escape analysis (selfhost/arena.src): its
# ARENA001/ARENA002 findings must be byte-identical to the Go reference
# `machin arenatest --program`. Proves the MFL port reproduces the Go compile-time oracle exactly.
set -u
N="nice -n 15"
MACHIN=./bin/machin
T=$(mktemp -d)
pass=0; fail=0

echo "building Go machin (oracle) + MFL arena pass…"
GOMAXPROCS=4 $N go build -trimpath -o bin/machin . || { echo "go build failed"; exit 1; }
$N "$MACHIN" encode selfhost/lex.src selfhost/parse.src selfhost/check.src \
    selfhost/checkgen.src selfhost/cgen.src selfhost/cgbuiltin.src selfhost/alias.src selfhost/cgagg.src \
    selfhost/cgffi.src selfhost/cgprelude.src selfhost/cgprog.src selfhost/compile.src \
    selfhost/arena.src selfhost/arenastore.src selfhost/arenamain.src > "$T/sh.mfl" || { echo "encode failed"; exit 1; }
$N "$MACHIN" build "$T/sh.mfl" -o selfhost/mfl-arena || { echo "build failed"; exit 1; }
echo "built selfhost/mfl-arena"

run() { # file label
  $N "$MACHIN" arenatest --program "$1" > "$T/o.txt" 2>/dev/null
  $N ./selfhost/mfl-arena --program "$1" > "$T/m.txt" 2>/dev/null
  if diff -q "$T/o.txt" "$T/m.txt" >/dev/null; then pass=$((pass+1)); echo "ok   $2"; else
    fail=$((fail+1)); echo "MISMATCH: $2"; echo " oracle:"; cat "$T/o.txt"; echo " mfl:"; cat "$T/m.txt"; fi
}

# ARENA001 escape vectors (a value allocated inside the block reaches an outer-scoped location).
printf 'func f() (r){arena{s:="x"+str(1) r=s}}\nfunc main(){println(f())}\n' > "$T/e1"; run "$T/e1" "named-return escape (ARENA001)"
printf 'func f() (r){x:="" arena{x="a"+str(2)} r=x}\nfunc main(){println(f())}\n' > "$T/e2"; run "$T/e2" "outer-var escape (ARENA001)"
printf 'func f() (r){xs:=[]int{} arena{xs=append(xs,len("q"))} r=str(len(xs))}\nfunc main(){println(f())}\n' > "$T/e3"; run "$T/e3" "append-outer-slice (ARENA001)"
printf 'type P struct{name string}\nfunc f() (r){p:=P{"init"} arena{p.name="n"+str(1)} r=p.name}\nfunc main(){println(f())}\n' > "$T/e4"; run "$T/e4" "struct-field escape (ARENA001)"

# ARENA002: any return inside an arena block.
printf 'func f(n) (r){arena{return "v"+str(n)} r=""}\nfunc main(){println(f(1))}\n' > "$T/r1"; run "$T/r1" "tainted return in arena (ARENA002)"
printf 'func f(n) (r){arena{s:="x"+str(n) println(s) return n} r=0}\nfunc main(){println(str(f(2)))}\n' > "$T/r2"; run "$T/r2" "scalar/bare return in arena (ARENA002)"

# clean: legitimate arena patterns must produce NOTHING.
printf 'func f(n) (r){total:=0 arena{s:="i"+str(n) total=total+len(s)} r=total}\nfunc main(){println(str(f(3)))}\n' > "$T/c1"; run "$T/c1" "scalar accumulator (clean)"
printf 'func f(p) (r){arena{r=p}}\nfunc main(){println(f("hi"))}\n' > "$T/c2"; run "$T/c2" "param passed out (clean)"
printf 'func f(n) (r){arena{s:="x"+str(n) t:=s+"!" println(t)} r="done"}\nfunc main(){println(f(2))}\n' > "$T/c3"; run "$T/c3" "all-inner (clean)"
printf 'func f(ch){arena{ch<-"msg"+str(1)}}\nfunc main(){ch:=make(chan string) go f(ch) println(<-ch)}\n' > "$T/c4"; run "$T/c4" "channel send is safe (clean)"
printf 'func f(a) (r){r=a+1}\nfunc main(){println(str(f(2)))}\n' > "$T/c5"; run "$T/c5" "no arena block (clean)"

# ARENA001 channel hand-offs (#740): a channel made inside an arena block is
# reclaimed when the block exits, so it must not reach another goroutine, a
# channel send, or a select send — the spawned side can outlive the block.
printf 'func g(c){println(<-c)}\nfunc f(){arena{c:=make(chan int) go g(c)}}\nfunc main(){f()}\n' > "$T/ch1"; run "$T/ch1" "arena chan to go (ARENA001)"
printf 'func f(){arena{c:=make(chan int) d:=make(chan chan int) d<-c println(1)}}\nfunc main(){f()}\n' > "$T/ch2"; run "$T/ch2" "arena chan sent on chan (ARENA001)"
printf 'func f(){arena{c:=make(chan int) d:=make(chan chan int) select{case d<-c: case <-d:} println(1)}}\nfunc main(){f()}\n' > "$T/ch3"; run "$T/ch3" "arena chan select-send (ARENA001)"
printf 'type W struct{c chan int  n int}\nfunc g(w W){println(w.n)}\nfunc f(){arena{w:=W{make(chan int),7} go g(w)}}\nfunc main(){f()}\n' > "$T/ch4"; run "$T/ch4" "struct carrying chan to go (ARENA001)"
printf 'func f(){arena{c:=make(chan int) close(c) v:=<-c println(v)}}\nfunc main(){f()}\n' > "$T/ch5"; run "$T/ch5" "chan closed+drained inside arena (clean)"
printf 'func f(){arena{c:=make(chan int) d:=make(chan int) select{case v:=<-c: println(v) case d<-1: default:} println(1)}}\nfunc main(){f()}\n' > "$T/ch6"; run "$T/ch6" "select on arena chans inside block (clean)"
printf 'type W2 struct{n int}\nfunc g(w W2){println(w.n)}\nfunc f(){arena{w:=W2{7} go g(w)}}\nfunc main(){f()}\n' > "$T/ch7"; run "$T/ch7" "plain struct to go (clean)"

# finer place-path granularity: arena memory into an inner container's field/element taints that
# place, so escaping the whole container is caught; extracting a DIFFERENT clean field is not.
printf 'type Box struct{items []string}\nfunc f(seed) (r){arena{p:=Box{seed} p.items=append(p.items,"x"+str(1)) r=p}}\nfunc main(){b:=f([]string{}) println(str(len(b.items)))}\n' > "$T/sf1"; run "$T/sf1" "field-assign into inner struct then escape (ARENA001)"
printf 'func f(seed) (r){arena{xs:=seed xs[0]="a"+str(1) r=xs}}\nfunc main(){b:=f([]string{"z"}) println(b[0])}\n' > "$T/sf2"; run "$T/sf2" "index-assign into inner slice then escape (ARENA001)"
printf 'type Pair struct{a []string  b []string}\nfunc f(s1,s2) (r){arena{p:=Pair{s1,s2} p.a=append(p.a,"x"+str(1)) r=p.b}}\nfunc main(){z:=f([]string{},[]string{"ok"}) println(z[0])}\n' > "$T/sf3"; run "$T/sf3" "extract a different clean field (clean)"

# interprocedural provenance: a pass-through helper must NOT flag; a fresh-allocating one must.
printf 'func idp(s) (r){r=s}\nfunc f(p) (r){x:="" arena{x=idp(p)} r=x}\nfunc main(){println(f("hi"))}\n' > "$T/i1"; run "$T/i1" "pass-through helper (clean)"
printf 'func wrap(s) (r){r="["+s+"]"}\nfunc f(p) (r){x:="" arena{x=wrap(p)} r=x}\nfunc main(){println(f("hi"))}\n' > "$T/i2"; run "$T/i2" "fresh-allocating helper (ARENA001)"

# stores the block does not spell out: callees, closures, second names, sends.
printf 'func s(w,i){w[0]="e"+str(i)}\nfunc main(){w:=[]string{"b"} arena{s(w,1)} println(w[0])}\n' > "$T/st1"; run "$T/st1" "callee stores into a parameter (ARENA001)"
printf 'func b(m,i){m["k"]="v"+str(i)}\nfunc a(m,i){b(m,i)}\nfunc main(){m:=make(map[string]string) arena{a(m,1)} println(m["k"])}\n' > "$T/st2"; run "$T/st2" "two calls deep into a map (ARENA001)"
printf 'type E struct{name string}\nfunc main(){w:=[]E{E{name:"b"}} arena{w[0]=E{name:"d"+str(1)}} println(w[0].name)}\n' > "$T/st3"; run "$T/st3" "struct of a string stored (ARENA001)"
printf 'func main(){g:=[][]string{[]string{"a"}} arena{row:=g[0] row[0]="r"+str(1)} println(g[0][0])}\n' > "$T/st4"; run "$T/st4" "second name for an outer slice (ARENA001)"
printf 'var g=[]string{"a"}\nfunc s(i){g[0]="e"+str(i)}\nfunc main(){arena{s(1)} println(g[0])}\n' > "$T/st5"; run "$T/st5" "global element written in a callee, runtime copies it (clean)"
printf 'var g=""\nfunc s(v){g=v}\nfunc main(){arena{s("a"+str(1))} println(g)}\n' > "$T/st6"; run "$T/st6" "fresh argument into a global, runtime copies it (clean)"
printf 'func main(){w:=[]string{"a"} set:=func(i){w[0]="c"+str(i)} arena{set(8)} println(w[0])}\n' > "$T/st7"; run "$T/st7" "closure stores into a capture (ARENA001)"
printf 'func main(){s:="" set:=func(i){s="c"+str(i) println(s)} arena{set(8)} println(s)}\n' > "$T/st8"; run "$T/st8" "closure rebinds a capture (ARENA001)"
printf 'func r(f){f()}\nfunc main(){s:="" arena{r(func(){s="h"+str(1) println(s)})} println(s)}\n' > "$T/st9"; run "$T/st9" "closure called by a callee (ARENA001)"
printf 'func main(){c:=make(chan func) arena{s:="c"+str(1) c<-func(){println(s)}} f:=<-c f()}\n' > "$T/st10"; run "$T/st10" "closure sent (ARENA001)"
printf 'func t(d){c:=make(chan int) d<-c}\nfunc main(){d:=make(chan chan int) arena{t(d)} x:=<-d close(x)}\n' > "$T/st11"; run "$T/st11" "channel sent by a callee (ARENA001)"
printf 'func feed(c){c<-"x"}\nfunc main(){c:=make(chan string) go feed(c) s:="" arena{s=<-c} println(s)}\n' > "$T/st12"; run "$T/st12" "receive into an outer variable (ARENA001)"
printf 'var g=[]string{"a"}\nfunc s(w,i){w[0]="e"+str(i)}\nfunc main(){arena{s(g,1)} println(g[0])}\n' > "$T/st13"; run "$T/st13" "global passed as a parameter (ARENA001)"

# type walks: recursive and widely shared struct types, and no depth limit.
printf 'type N struct{a []N  b []N  c []N  d []N  e []N  f []N  g []N  h []N  i []N  j []N  s string}\nfunc main(){c:=make(chan N) arena{y:=N{[]N{},[]N{},[]N{},[]N{},[]N{},[]N{},[]N{},[]N{},[]N{},[]N{},"a"+str(1)} c<-y} x:=<-c println(x.s)}\n' > "$T/ty1"; run "$T/ty1" "recursive struct sent on a channel (clean)"
printf 'type D0 struct{n []D1}\ntype D1 struct{n []D2}\ntype D2 struct{n []D3}\ntype D3 struct{n []D4}\ntype D4 struct{n []D5}\ntype D5 struct{n []D6}\ntype D6 struct{n []D7}\ntype D7 struct{n []D8}\ntype D8 struct{n []D9}\ntype D9 struct{n []D10}\ntype D10 struct{c chan int}\nfunc main(){c:=make(chan D0) arena{y:=D0{[]D1{}} c<-y} x:=<-c println(str(len(x.n)))}\n' > "$T/ty2"; run "$T/ty2" "channel buried deeper than eight types (ARENA001)"
printf 'type E struct{name string}\nvar g=E{name:"a"}\nfunc s(){g=E{name:"c"+str(1)}}\nfunc main(){arena{g=E{name:"b"+str(1)} s()} println(g.name)}\n' > "$T/sc4"; run "$T/sc4" "struct of strings into a global (clean)"
printf 'var g=[]int{}\nfunc main(){arena{g=make([]int,2)} println(str(len(g)))}\n' > "$T/sc5"; run "$T/sc5" "make into a global (clean)"
printf 'func up(w){e:=w[0] e.x=e.x+1 w[0]=e}\ntype E struct{x int  name string}\nfunc main(){w:=[]E{E{x:0,name:"n"+str(1)}} arena{up(w)} println(w[0].name)}\n' > "$T/sc1"; run "$T/sc1" "update of old values (clean)"
printf 'func fill(o,n){o[0]="f"+str(n)}\nfunc main(){t:=0 arena{x:=[]string{""} fill(x,1) t=t+len(x[0])} println(str(t))}\n' > "$T/sc2"; run "$T/sc2" "callee fills a block local (clean)"
printf 'func t(c,s){c<-func(){println(s)}}\nfunc main(){c:=make(chan func) s:="o"+str(1) arena{t(c,s)} f:=<-c f()}\n' > "$T/sc3"; run "$T/sc3" "closure over an old value sent (clean)"

echo
echo "self-hosted arena oracle-diff: $pass pass, $fail fail"
rm -rf "$T"
[ "$fail" -eq 0 ]
