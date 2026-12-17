package main

import (
"archive/zip"
"bytes"
"context"
_ "embed"
"encoding/base64"
"encoding/json"
"fmt"
"io"
"net"
"net/http"
"os"
"os/exec"
"path/filepath"
"runtime"
"strconv"
"strings"
"sync"
"sync/atomic"
"syscall"
"time"
)

//go:embed index.html
var gameHTML string

var lastHB int64
var gotHB int32
var byeAt int64
var genMu sync.Mutex
var genBusy bool

var nMu sync.Mutex
var nRunning bool
var nStage string
var nDone int64
var nTotal int64
var nMsg string
var nErr string
var nCancel context.CancelFunc

func hiddenAttr() *syscall.SysProcAttr {
return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
func hidden(name string, args ...string) *exec.Cmd {
c := exec.Command(name, args...)
c.SysProcAttr = hiddenAttr()
return c
}
func openBrowser(url string) {
if err := hidden("cmd", "/c", "start", "", url).Start(); err != nil {
_ = hidden("rundll32", "url.dll,FileProtocolHandler", url).Start()
}
}
func exeDir() string    { e, _ := os.Executable(); return filepath.Dir(e) }
func wordsPath() string { return filepath.Join(exeDir(), "words.json") }
func sdDir() string     { return filepath.Join(exeDir(), "sd") }
func srcPath() string   { return filepath.Join(sdDir(), "sources.json") }

func findSD() (string, string) {
dir := sdDir()
exe := ""
for _, n := range []string{"sd-cli.exe", "sd.exe", "stable-diffusion.exe", "main.exe"} {
p := filepath.Join(dir, n)
if st, err := os.Stat(p); err == nil && !st.IsDir() {
exe = p
break
}
}
model := ""
entries, _ := os.ReadDir(dir)
for _, ext := range []string{".gguf", ".safetensors", ".ckpt", ".bin"} {
for _, e := range entries {
if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ext) {
model = filepath.Join(dir, e.Name())
break
}
}
if model != "" {
break
}
}
return exe, model
}
func a1111Alive() bool {
c := &http.Client{Timeout: 900 * time.Millisecond}
r, err := c.Get("http://127.0.0.1:7860/")
if err != nil {
return false
}
r.Body.Close()
return true
}
func backend() (string, string, string) {
exe, model := findSD()
if exe != "" && model != "" {
return "sdcpp", exe, model
}
if a1111Alive() {
return "a1111", "", ""
}
return "none", exe, model
}
func setProg(stage, msg string, done, total int64) {
nMu.Lock()
nStage, nMsg = stage, msg
atomic.StoreInt64(&nDone, done)
atomic.StoreInt64(&nTotal, total)
nMu.Unlock()
}
func download(ctx context.Context, url, dst string, stage string) error {
req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
req.Header.Set("User-Agent", "zvuki-game")
c := &http.Client{Timeout: 0}
resp, err := c.Do(req)
if err != nil {
return err
}
defer resp.Body.Close()
if resp.StatusCode != 200 {
return fmt.Errorf("http %d", resp.StatusCode)
}
f, err := os.Create(dst)
if err != nil {
return err
}
defer f.Close()
total := resp.ContentLength
var done int64
buf := make([]byte, 256*1024)
for {
n, er := resp.Body.Read(buf)
if n > 0 {
if _, we := f.Write(buf[:n]); we != nil {
return we
}
done += int64(n)
setProg(stage, url, done, total)
}
if er == io.EOF {
break
}
if er != nil {
return er
}
if ctx.Err() != nil {
return ctx.Err()
}
}
return nil
}
func unzipEngine(zipPath string) error {
zr, err := zip.OpenReader(zipPath)
if err != nil {
return err
}
defer zr.Close()
for _, f := range zr.File {
base := filepath.Base(f.Name)
low := strings.ToLower(base)
if f.FileInfo().IsDir() {
continue
}
if !strings.HasSuffix(low, ".exe") && !strings.HasSuffix(low, ".dll") {
continue
}
rc, err := f.Open()
if err != nil {
continue
}
out, err := os.Create(filepath.Join(sdDir(), base))
if err != nil {
rc.Close()
continue
}
_, _ = io.Copy(out, rc)
out.Close()
rc.Close()
}
return nil
}
func defaultSources() []string {
return []string{
"https://huggingface.co/leexamp/stable-diffusion-v2-1-GGUF/resolve/main/stable_diffusion-ema-pruned-v2-1_768.q4_1.gguf",
"https://huggingface.co/leejet/stable-diffusion-v2-1-GGUF/resolve/main/stable-diffusion-v2-1-Q4_1.gguf",
"https://huggingface.co/second-state/stable-diffusion-2-1-GGUF/resolve/main/stable-diffusion-2-1-Q4_1.gguf",
}
}
func loadSources() []string {
b, err := os.ReadFile(srcPath())
if err == nil {
var a []string
if json.Unmarshal(b, &a) == nil && len(a) > 0 {
return a
}
}
d := defaultSources()
bb, _ := json.MarshalIndent(d, "", "  ")
_ = os.WriteFile(srcPath(), bb, 0644)
return d
}
func installNeuro() {
nMu.Lock()
if nRunning {
nMu.Unlock()
return
}
nRunning = true
nErr = ""
ctx, cancel := context.WithCancel(context.Background())
nCancel = cancel
nMu.Unlock()
defer func() {
nMu.Lock()
nRunning = false
nCancel = nil
nMu.Unlock()
}()
_ = os.MkdirAll(sdDir(), 0755)
exe, model := findSD()
if exe == "" {
setProg("engine", "Ищу движок stable-diffusion.cpp…", 0, 0)
req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/repos/leejet/stable-diffusion.cpp/releases", nil)
req.Header.Set("User-Agent", "zvuki-game")
c := &http.Client{Timeout: 30 * time.Second}
resp, err := c.Do(req)
if err != nil {
nMu.Lock(); nErr = "Нет сети или GitHub недоступен: " + err.Error(); nMu.Unlock()
return
}
var rels []struct {
TagName string
Assets  []struct{ Name, BrowserDownloadURL string }
}
_ = json.NewDecoder(resp.Body).Decode(&rels)
resp.Body.Close()
pick := ""
fallback := ""
for _, rel := range rels {
for _, a := range rel.Assets {
n := strings.ToLower(a.Name)
if !strings.HasSuffix(n, ".zip") || !strings.Contains(n, "win") {
continue
}
if fallback == "" {
fallback = a.BrowserDownloadURL
}
if strings.Contains(n, "cuda") {
pick = a.BrowserDownloadURL
break
}
}
if pick != "" {
break
}
}
if pick == "" {
for _, rel := range rels {
for _, a := range rel.Assets {
n := strings.ToLower(a.Name)
if strings.HasSuffix(n, ".zip") && strings.Contains(n, "win") && strings.Contains(n, "avx2") {
pick = a.BrowserDownloadURL
break
}
}
if pick != "" {
break
}
}
}
if pick == "" {
pick = fallback
}
if pick == "" {
nMu.Lock(); nErr = "Не нашёл готовый sd.exe в релизах. Положите sd.exe в папку sd вручную."; nMu.Unlock()
return
}
zp := filepath.Join(sdDir(), "engine.zip")
if err := download(ctx, pick, zp, "engine"); err != nil {
nMu.Lock(); nErr = "Скачивание движка: " + err.Error(); nMu.Unlock()
return
}
setProg("engine", "Распаковываю…", 0, 0)
if err := unzipEngine(zp); err != nil {
nMu.Lock(); nErr = "Распаковка: " + err.Error(); nMu.Unlock()
return
}
_ = os.Remove(zp)
exe, _ = findSD()
if exe == "" {
nMu.Lock(); nErr = "В архиве не оказалось sd.exe."; nMu.Unlock()
return
}
}
if model == "" {
srcs := loadSources()
ok := false
for _, u := range srcs {
setProg("model", "Скачиваю модель (это надолго)…", 0, 0)
mp := filepath.Join(sdDir(), "model.gguf")
if err := download(ctx, u, mp, "model"); err != nil {
_ = os.Remove(mp)
continue
}
if st, err := os.Stat(mp); err == nil && st.Size() > 50*1024*1024 {
ok = true
break
}
_ = os.Remove(mp)
}
if !ok {
nMu.Lock(); nErr = "Модель не скачалась. Положите любой .gguf в папку sd вручную (см. PUT_MODEL_HERE.txt)."; nMu.Unlock()
return
}
}
setProg("ready", "Нейросеть готова!", 1, 1)
}

func writeImg(w http.ResponseWriter, b64 string) {
w.Header().Set("Content-Type", "application/json")
_ = json.NewEncoder(w).Encode(map[string]string{"img": "data:image/png;base64," + b64})
}

func main() {
atomic.StoreInt64(&lastHB, time.Now().UnixMilli())
_ = os.MkdirAll(sdDir(), 0755)
mux := http.NewServeMux()
mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
if r.URL.Path != "/" {
http.NotFound(w, r)
return
}
w.Header().Set("Content-Type", "text/html; charset=utf-8")
w.Header().Set("Cache-Control", "no-store")
fmt.Fprint(w, gameHTML)
})
mux.HandleFunc("/hb", func(w http.ResponseWriter, r *http.Request) {
atomic.StoreInt64(&lastHB, time.Now().UnixMilli())
atomic.StoreInt32(&gotHB, 1)
w.WriteHeader(204)
})
mux.HandleFunc("/bye", func(w http.ResponseWriter, r *http.Request) {
atomic.StoreInt64(&byeAt, time.Now().UnixMilli())
w.WriteHeader(204)
})
mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
mux.HandleFunc("/api/words", func(w http.ResponseWriter, r *http.Request) {
if r.Method == http.MethodPost {
b, _ := io.ReadAll(r.Body)
_ = os.WriteFile(wordsPath(), b, 0644)
w.WriteHeader(204)
return
}
b, err := os.ReadFile(wordsPath())
if err != nil {
b = []byte("[]")
}
w.Header().Set("Content-Type", "application/json; charset=utf-8")
w.Write(b)
})
mux.HandleFunc("/api/sdstatus", func(w http.ResponseWriter, r *http.Request) {
b, exe, model := backend()
w.Header().Set("Content-Type", "application/json; charset=utf-8")
_ = json.NewEncoder(w).Encode(map[string]interface{}{
"backend": b, "dir": sdDir(), "exeFound": exe != "", "modelFound": model != "", "model": filepath.Base(model),
})
})
mux.HandleFunc("/api/neuro/progress", func(w http.ResponseWriter, r *http.Request) {
nMu.Lock()
st := map[string]interface{}{
"running": nRunning, "stage": nStage, "msg": nMsg, "err": nErr,
"done": atomic.LoadInt64(&nDone), "total": atomic.LoadInt64(&nTotal),
}
nMu.Unlock()
exe, model := findSD()
st["ready"] = exe != "" && model != ""
w.Header().Set("Content-Type", "application/json; charset=utf-8")
_ = json.NewEncoder(w).Encode(st)
})
mux.HandleFunc("/api/neuro/install", func(w http.ResponseWriter, r *http.Request) {
nMu.Lock()
run := nRunning
nMu.Unlock()
if run {
http.Error(w, "already", 429)
return
}
go installNeuro()
w.WriteHeader(202)
})
mux.HandleFunc("/api/neuro/cancel", func(w http.ResponseWriter, r *http.Request) {
nMu.Lock()
if nCancel != nil {
nCancel()
}
nMu.Unlock()
w.WriteHeader(204)
})
mux.HandleFunc("/api/img", func(w http.ResponseWriter, r *http.Request) {
genMu.Lock()
if genBusy {
genMu.Unlock()
http.Error(w, "busy", 429)
return
}
genBusy = true
genMu.Unlock()
defer func() { genMu.Lock(); genBusy = false; genMu.Unlock() }()
var req struct{ Word string }
_ = json.NewDecoder(r.Body).Decode(&req)
prompt := "simple flat cartoon illustration of " + req.Word + ", children book style, plain white background, centered, no text"
neg := "text, letters, watermark, scary, blood, photo, realistic, complex background"
b, exe, model := backend()
switch b {
case "sdcpp":
ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
defer cancel()
out := filepath.Join(os.TempDir(), fmt.Sprintf("zvuki-%d.png", time.Now().UnixNano()))
defer os.Remove(out)
low := strings.ToLower(model)
steps, cfg := "22", "7"
if strings.Contains(low, "v1-5") || strings.Contains(low, "v1.5") || strings.Contains(low, "sd1.5") {
steps, cfg = "18", "6"
}
if strings.Contains(low, "turbo") || strings.Contains(low, "lightning") || strings.Contains(low, "lcm") || strings.Contains(low, "hyper") {
steps, cfg = "4", "1"
}
th := runtime.NumCPU() / 2
if th < 1 {
th = 1
}
if th > 8 {
th = 8
}
imgW, imgH := "512", "512"
if strings.Contains(low, "v2-1") || strings.Contains(low, "v2.1") || strings.Contains(low, "768") {
imgW, imgH = "768", "768"
}
cmd := exec.CommandContext(ctx, exe, "-m", model, "-p", prompt, "-n", neg, "--steps", steps, "-W", imgW, "-H", imgH, "--cfg-scale", cfg, "-t", strconv.Itoa(th), "-o", out)
cmd.SysProcAttr = hiddenAttr()
if err := cmd.Run(); err != nil {
http.Error(w, "sd run: "+err.Error(), 502)
return
}
data, err := os.ReadFile(out)
if err != nil || len(data) == 0 {
http.Error(w, "no output", 502)
return
}
writeImg(w, base64.StdEncoding.EncodeToString(data))
case "a1111":
payload := map[string]interface{}{"prompt": prompt, "negative_prompt": neg, "steps": 10, "width": 256, "height": 256, "cfg_scale": 5, "sampler_name": "Euler a"}
bs, _ := json.Marshal(payload)
c := &http.Client{Timeout: 180 * time.Second}
resp, err := c.Post("http://127.0.0.1:7860/sdapi/v1/txt2img", "application/json", bytes.NewReader(bs))
if err != nil {
http.Error(w, "sd error", 502)
return
}
defer resp.Body.Close()
var out struct{ Images []string }
_ = json.NewDecoder(resp.Body).Decode(&out)
if len(out.Images) == 0 {
http.Error(w, "empty", 502)
return
}
writeImg(w, out.Images[0])
default:
http.Error(w, "no local backend", 503)
}
})
ln, err := net.Listen("tcp", "127.0.0.1:0")
if err != nil {
os.Exit(1)
}
url := fmt.Sprintf("http://127.0.0.1:%d/", ln.Addr().(*net.TCPAddr).Port)
go func() { _ = http.Serve(ln, mux) }()
openBrowser(url)
start := time.Now()
for {
time.Sleep(1200 * time.Millisecond)
now := time.Now().UnixMilli()
idle := now - atomic.LoadInt64(&lastHB)
bye := atomic.LoadInt64(&byeAt)
if bye > 0 && now-bye > 3500 && idle > 3500 {
os.Exit(0)
}
if atomic.LoadInt32(&gotHB) == 1 && idle > 75000 {
os.Exit(0)
}
if atomic.LoadInt32(&gotHB) == 0 && time.Since(start) > 60*time.Second {
os.Exit(0)
}
}
}