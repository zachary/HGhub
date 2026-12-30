package hpp

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buke/quickjs-go"
	"github.com/evanw/esbuild/pkg/api"
)

//go:embed prelude.js
var runtimeAssets embed.FS

var preludeSource = mustReadPrelude()

func mustReadPrelude() string {
	raw, err := runtimeAssets.ReadFile("prelude.js")
	if err != nil {
		panic("prelude.js missing: " + err.Error())
	}
	return string(raw)
}

type engineGuard struct {
	shutdown    atomic.Bool
	sliceStart  atomic.Int64
	deadline    atomic.Int64
	cancelled   atomic.Bool
	interrupted atomic.Bool
	disposing   atomic.Bool
}

func (g *engineGuard) resetSlice() {
	g.sliceStart.Store(time.Now().UnixNano())
}

func (g *engineGuard) shouldStop() bool {
	if g.disposing.Load() {
		return false
	}
	if g.shutdown.Load() || g.cancelled.Load() {
		g.interrupted.Store(true)
		return true
	}
	if dl := g.deadline.Load(); dl > 0 && time.Now().UnixNano() >= dl {
		g.interrupted.Store(true)
		return true
	}
	start := g.sliceStart.Load()
	if start > 0 && time.Since(time.Unix(0, start)) > 1200*time.Millisecond {
		g.interrupted.Store(true)
		return true
	}
	return false
}

type Engine struct {
	rt          *quickjs.Runtime
	ctx         *quickjs.Context
	api         *quickjs.Value
	factory     *quickjs.Value
	mediaCaps   MediaCapabilities
	guard       *engineGuard
	logs        *LogBuffer
	nativeRef   *Native
	outgoing    []map[string]any
	finished    [][2]string
	initialized bool
	installDL   time.Time
	inspectDL   time.Time
}

const memoryLimit = 64 * 1024 * 1024
const maxStackSize = 1024 * 1024
const maxSourceSize = 2 * 1024 * 1024

func transformModule(source string) (string, error) {
	result := api.Transform(source, api.TransformOptions{
		Loader:     api.LoaderJS,
		Format:     api.FormatCommonJS,
		Target:     api.ES2022,
		Sourcefile: "plugin.js",
	})
	if len(result.Errors) > 0 {
		msg := result.Errors[0]
		text := msg.Text
		if msg.Location != nil {
			text = fmt.Sprintf("%s (line %d)", text, msg.Location.Line)
		}
		return "", Invalid("插件文件解析失败：" + text)
	}
	return string(result.Code), nil
}

func newEngine(logs *LogBuffer, guard *engineGuard) (*Engine, error) {
	if guard == nil {
		guard = &engineGuard{}
	}
	rt := quickjs.NewRuntime()
	rt.SetMemoryLimit(memoryLimit)
	rt.SetMaxStackSize(maxStackSize)
	ctx := rt.NewContext()
	if ctx == nil {
		rt.Close()
		return nil, Internal("无法创建 JS 运行时")
	}
	eng := &Engine{rt: rt, ctx: ctx, guard: guard}
	rt.SetInterruptHandler(func() int {
		if guard.shouldStop() {
			return 1
		}
		return 0
	})
	globals := ctx.Globals()
	globals.Set("__hppSync", ctx.NewFunction(func(c *quickjs.Context, this *quickjs.Value, args []*quickjs.Value) *quickjs.Value {
		if len(args) < 3 {
			return c.NewString(hostResponse(Transfer{}, Invalid("宿主桥接参数无效")))
		}
		op := args[0].String()
		raw := args[1].String()
		scope := args[2].String()
		var params Transfer
		if err := json.Unmarshal([]byte(raw), &params); err != nil {
			return c.NewString(hostResponse(Transfer{}, Invalid("宿主桥接参数无效")))
		}
		if err := params.Validate(8 * 1024 * 1024); err != nil {
			return c.NewString(hostResponse(Transfer{}, err))
		}
		result, err := eng.native().Sync(op, params, scope)
		return c.NewString(hostResponse(result, err))
	}))
	globals.Set("__hppSend", ctx.NewFunction(func(c *quickjs.Context, this *quickjs.Value, args []*quickjs.Value) *quickjs.Value {
		if len(args) > 0 {
			var msg map[string]any
			if json.Unmarshal([]byte(args[0].String()), &msg) == nil {
				eng.outgoing = append(eng.outgoing, msg)
			}
		}
		return c.NewUndefined()
	}))
	globals.Set("__hppFinish", ctx.NewFunction(func(c *quickjs.Context, this *quickjs.Value, args []*quickjs.Value) *quickjs.Value {
		if len(args) >= 2 {
			eng.finished = append(eng.finished, [2]string{args[0].String(), args[1].String()})
		}
		return c.NewUndefined()
	}))
	guard.resetSlice()
	prelude := ctx.Eval(preludeSource, quickjs.EvalFileName("prelude.js"))
	if prelude == nil || prelude.IsException() {
		err := exceptionError(ctx)
		eng.close()
		return nil, Internal("宿主前导脚本加载失败：" + err.Error())
	}
	for _, name := range []string{"__hppSync", "__hppSend", "__hppFinish"} {
		globals.Delete(name)
	}
	eng.api = prelude
	eng.logs = logs
	return eng, nil
}

func exceptionError(ctx *quickjs.Context) error {
	if err := ctx.Exception(); err != nil {
		return err
	}
	return errors.New("JavaScript 执行失败")
}

func jsErrorDetail(err error) string {
	if e, ok := err.(*quickjs.Error); ok && e.Stack != "" {
		return e.Stack
	}
	return err.Error()
}

func hostResponse(t Transfer, err error) string {
	if err != nil {
		raw, _ := json.Marshal(map[string]any{"ok": false, "error": AsPluginError(err)})
		return string(raw)
	}
	raw, _ := json.Marshal(map[string]any{"ok": true, "value": t})
	return string(raw)
}

func (e *Engine) native() *Native {
	if e.nativeRef == nil {
		e.nativeRef = NewNative(e.logs)
	}
	return e.nativeRef
}

func (e *Engine) inspect(source string) (Meta, error) {
	if len(source) > maxSourceSize {
		return Meta{}, Invalid("插件文件超过 2 MiB")
	}
	code, err := transformModule(source)
	if err != nil {
		return Meta{}, err
	}
	wrapped := "(function(){\"use strict\";var module={exports:{}};var exports=module.exports;\n" + code + "\n;return module.exports;})()"
	e.inspectDL = time.Now().Add(5 * time.Second)
	e.guard.deadline.Store(e.inspectDL.UnixNano())
	e.guard.resetSlice()
	result := e.ctx.Eval(wrapped, quickjs.EvalFileName("plugin.js"))
	e.guard.deadline.Store(0)
	if result == nil || result.IsException() {
		detail := exceptionError(e.ctx)
		return Meta{}, Internal("插件执行失败").withDetails(map[string]any{"engine": jsErrorDetail(detail)})
	}
	keys, err := result.PropertyNames()
	filteredKeys := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "__esModule" {
			continue
		}
		filteredKeys = append(filteredKeys, k)
	}
	if err != nil || len(filteredKeys) != 2 || !containsString(filteredKeys, "meta") || !containsString(filteredKeys, "default") {
		result.Free()
		return Meta{}, Internal("只允许 meta 与 default 两个导出")
	}
	factory := result.Get("default")
	if factory == nil || !factory.IsFunction() {
		result.Free()
		return Meta{}, Internal("插件 default 导出必须为工厂函数")
	}
	metaVal := result.Get("meta")
	raw := metaVal.JSONStringify()
	metaVal.Free()
	if raw == "" {
		factory.Free()
		result.Free()
		return Meta{}, Invalid("插件元信息无效")
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		factory.Free()
		result.Free()
		return Meta{}, Invalid("插件元信息无效")
	}
	meta, err := ParseMeta(parsed)
	if err != nil {
		factory.Free()
		result.Free()
		return Meta{}, err
	}
	e.factory = factory
	result.Free()
	return meta, nil
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func (e *Engine) waitPromise(promise *quickjs.Value, deadline time.Time) (*quickjs.Value, error) {
	e.guard.deadline.Store(deadline.UnixNano())
	e.installDL = deadline
	defer e.guard.deadline.Store(0)
	for {
		if e.guard.shutdown.Load() {
			return nil, Cancelled()
		}
		if e.guard.interrupted.Load() || time.Now().After(deadline) {
			return nil, Timeout()
		}
		state := promise.PromiseState()
		switch state {
		case quickjs.PromiseFulfilled:
			return promise.PromiseResult(), nil
		case quickjs.PromiseRejected:
			reason := promise.PromiseResult()
			msg := "插件执行失败"
			if reason != nil {
				msg = reason.String()
				reason.Free()
			}
			return nil, Internal(msg)
		}
		e.guard.resetSlice()
		ret := e.ctx.LoopOnce()
		if ret == -2 {
			detail := exceptionError(e.ctx)
			if e.guard.interrupted.Load() {
				return nil, Timeout()
			}
			return nil, Internal("插件执行失败").withDetails(map[string]any{"engine": jsErrorDetail(detail)})
		}
		if ret == -1 {
			time.Sleep(2 * time.Millisecond)
		}
	}
}

func (e *Engine) install(meta Meta, settings, endpoint any, media MediaCapabilities, webLogin bool) ([]string, error) {
	if e.factory == nil {
		return nil, Internal("插件工厂缺失")
	}
	config, err := json.Marshal(map[string]any{
		"meta": meta, "settings": settings, "endpoint": endpoint, "media": media, "webLogin": webLogin,
	})
	if err != nil {
		return nil, Internal("插件初始化配置无效")
	}
	fn := e.api.Get("install")
	if fn == nil || !fn.IsFunction() {
		fn.Free()
		return nil, Internal("宿主前导脚本缺失 install")
	}
	e.guard.resetSlice()
	configVal := e.ctx.NewString(string(config))
	promise := fn.Execute(e.api, e.factory, configVal)
	configVal.Free()
	fn.Free()
	if promise == nil || promise.IsException() {
		detail := exceptionError(e.ctx)
		return nil, Internal("插件初始化失败").withDetails(map[string]any{"engine": jsErrorDetail(detail)})
	}
	result, err := e.waitPromise(promise, time.Now().Add(5*time.Second))
	promise.Free()
	if err != nil {
		return nil, err
	}
	raw := ""
	if result != nil {
		raw = result.String()
		result.Free()
	}
	var methods []string
	if json.Unmarshal([]byte(raw), &methods) != nil {
		return nil, Internal("能力发现失败")
	}
	if methods == nil {
		methods = []string{}
	}
	e.initialized = true
	e.mediaCaps = media
	return methods, nil
}

func (e *Engine) invoke(name string, args ...*quickjs.Value) error {
	e.guard.resetSlice()
	fn := e.api.Get(name)
	if fn == nil || !fn.IsFunction() {
		fn.Free()
		return Internal("宿主前导脚本缺失 " + name)
	}
	result := fn.Execute(e.api, args...)
	fn.Free()
	if result == nil || result.IsException() {
		detail := exceptionError(e.ctx)
		if e.guard.interrupted.Load() {
			return Timeout()
		}
		return Internal("插件执行失败").withDetails(map[string]any{"engine": jsErrorDetail(detail)})
	}
	result.Free()
	return nil
}

func (e *Engine) invokeString(name string, args ...string) error {
	values := make([]*quickjs.Value, len(args))
	for i, arg := range args {
		values[i] = e.ctx.NewString(arg)
	}
	err := e.invoke(name, values...)
	for _, v := range values {
		if v != nil {
			v.Free()
		}
	}
	return err
}

func (e *Engine) startCall(id, method string, params Transfer, deadlineUnixMS uint64) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return Internal("无效插件参数")
	}
	return e.invokeString("start", id, method, string(raw), fmt.Sprintf("%d", deadlineUnixMS))
}

func (e *Engine) deliver(id, response string) {
	if err := e.invokeString("deliver", id, response); err != nil {
		// Delivery errors are surfaced by the next pump failure path.
		_ = err
	}
}

func (e *Engine) cancelCall(id string) {
	if err := e.invokeString("cancel", id); err != nil {
		_ = err
	}
}

func (e *Engine) setDeadline(id string, value *uint64) {
	e.guard.resetSlice()
	fn := e.api.Get("setDeadline")
	if fn == nil || !fn.IsFunction() {
		fn.Free()
		return
	}
	idVal := e.ctx.NewString(id)
	var deadlineVal *quickjs.Value
	if value == nil {
		deadlineVal = e.ctx.NewUndefined()
	} else {
		deadlineVal = e.ctx.NewInt64(int64(*value))
	}
	result := fn.Execute(e.api, idVal, deadlineVal)
	if result != nil {
		if result.IsException() {
			e.ctx.Exception()
		}
		result.Free()
	}
	fn.Free()
	idVal.Free()
	if value != nil {
		deadlineVal.Free()
	}
}

func (e *Engine) pump() error {
	const maxRounds = 64
	for round := 0; round < maxRounds; round++ {
		e.guard.resetSlice()
		ret := e.ctx.LoopOnce()
		if ret == -2 {
			detail := exceptionError(e.ctx)
			if e.guard.interrupted.Load() {
				if e.guard.shutdown.Load() {
					return Cancelled()
				}
				return Timeout()
			}
			err := Internal("插件异步任务失败").withDetails(map[string]any{"engine": jsErrorDetail(detail)})
			if e.guard.interrupted.Load() {
				return Timeout()
			}
			return err
		}
		if ret == -1 {
			return nil
		}
	}
	return nil
}

func (e *Engine) close() {
	if e == nil {
		return
	}
	if e.initialized && e.api != nil && !e.guard.interrupted.Load() {
		e.guard.disposing.Store(true)
		if err := e.invoke("dispose"); err != nil {
			// dispose is best-effort on teardown
		}
		e.guard.disposing.Store(false)
	}
	if e.api != nil {
		e.api.Free()
		e.api = nil
	}
	if e.factory != nil {
		e.factory.Free()
		e.factory = nil
	}
	if e.ctx != nil {
		e.ctx.Close()
		e.ctx = nil
	}
	if e.rt != nil {
		e.rt.Close()
		e.rt = nil
	}
	e.api = nil
	e.factory = nil
	e.initialized = false
}

func (pe *PluginError) withDetails(details any) *PluginError {
	pe.Details = details
	return pe
}

func InspectSource(source string) (Meta, error) {
	if len(source) > maxSourceSize {
		return Meta{}, Invalid("插件文件超过 2 MiB")
	}
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	eng, err := newEngine(NewLogs(), nil)
	if err != nil {
		return Meta{}, err
	}
	defer eng.close()
	return eng.inspect(source)
}

func InspectWithMethods(source string, settings, endpoint any, media MediaCapabilities, webLogin bool) (Meta, []string, error) {
	if len(source) > maxSourceSize {
		return Meta{}, nil, Invalid("插件文件超过 2 MiB")
	}
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	eng, err := newEngine(NewLogs(), nil)
	if err != nil {
		return Meta{}, nil, err
	}
	defer eng.close()
	meta, err := eng.inspect(source)
	if err != nil {
		return Meta{}, nil, err
	}
	methods, err := eng.install(meta, settings, endpoint, media, webLogin)
	if err != nil {
		return Meta{}, nil, err
	}
	return meta, methods, nil
}

type callToken struct {
	cancelled atomic.Bool
}

type callOutcome struct {
	value Transfer
	err   error
}

type workerCall struct {
	id       string
	method   string
	params   Transfer
	budget   time.Duration
	userAuth bool
	deadline time.Time
	token    *callToken
	reply    chan callOutcome
}

const (
	msgCall = iota
	msgHostDone
	msgCancel
	msgStop
)

type workerMsg struct {
	kind     int
	call     *workerCall
	hostID   string
	response string
	cancelID string
}

type activeCall struct {
	call   *workerCall
	ctx    context.Context
	cancel context.CancelFunc
}

type hostTask struct {
	owner  string
	cancel context.CancelFunc
}

type Worker struct {
	methods []string
	media   MediaCapabilities
	inbox   chan workerMsg

	shutdown atomic.Bool
	closed   atomic.Bool
	exited   chan struct{}
	ready    chan error

	tokensMu sync.Mutex
	tokens   map[string]*callToken

	activeCalls atomic.Int32
	slots       chan struct{}

	faultMu sync.Mutex
	fault   *PluginError

	// engine-thread owned state
	source    string
	meta      Meta
	settings  any
	endpoint  any
	mediaCaps MediaCapabilities
	store     *Store
	network   *Network
	logs      *LogBuffer
	webLogin  bool
	engine    *Engine
	guard     *engineGuard
	active    *activeCall
	queue     []*workerCall
	tasks     map[string]hostTask
	hostTasks int
	failures  int
}

func SpawnWorker(ctx context.Context, source string, meta Meta, settings, endpoint any, store *Store, network *Network, logs *LogBuffer, media MediaCapabilities, webLogin bool) (*Worker, error) {
	if len(source) > maxSourceSize {
		return nil, Invalid("插件文件超过 2 MiB")
	}
	w := &Worker{
		methods:   []string{},
		media:     media,
		inbox:     make(chan workerMsg, 64),
		exited:    make(chan struct{}),
		ready:     make(chan error, 1),
		tokens:    map[string]*callToken{},
		slots:     make(chan struct{}, 40),
		source:    source,
		meta:      meta,
		settings:  settings,
		endpoint:  endpoint,
		mediaCaps: media,
		store:     store,
		network:   network,
		logs:      logs,
		webLogin:  webLogin,
		tasks:     map[string]hostTask{},
	}
	go w.run()
	select {
	case err := <-w.ready:
		if err != nil {
			return nil, err
		}
		return w, nil
	case <-ctx.Done():
		w.Stop()
		return nil, Cancelled()
	}
}

func (w *Worker) Methods() []string {
	out := make([]string, len(w.methods))
	copy(out, w.methods)
	return out
}

func (w *Worker) Media() MediaCapabilities {
	return w.media
}

func (w *Worker) Closed() bool {
	return w.closed.Load()
}

func (w *Worker) Exited() bool {
	select {
	case <-w.exited:
		return true
	default:
		return false
	}
}

func (w *Worker) ActiveCalls() int {
	return int(w.activeCalls.Load())
}

func (w *Worker) Fault() *PluginError {
	w.faultMu.Lock()
	defer w.faultMu.Unlock()
	return w.fault
}

func (w *Worker) setFault(err *PluginError) {
	w.faultMu.Lock()
	w.fault = err
	w.faultMu.Unlock()
}

func (w *Worker) Stop() {
	w.shutdown.Store(true)
	w.guardCancelAll()
	w.wake(workerMsg{kind: msgStop})
}

func (w *Worker) guardCancelAll() {
	w.tokensMu.Lock()
	for _, token := range w.tokens {
		token.cancelled.Store(true)
	}
	w.tokensMu.Unlock()
}

func (w *Worker) wake(msg workerMsg) {
	select {
	case w.inbox <- msg:
	default:
		go func() {
			select {
			case w.inbox <- msg:
			case <-w.exited:
			}
		}()
	}
}

func (w *Worker) Cancel(id string) {
	w.tokensMu.Lock()
	token := w.tokens[id]
	w.tokensMu.Unlock()
	if token != nil {
		token.cancelled.Store(true)
	}
	w.wake(workerMsg{kind: msgCancel, cancelID: id})
}

func (w *Worker) call(ctx context.Context, id, method string, params Transfer, budget time.Duration, userAuth bool) (Transfer, error) {
	if err := params.Validate(8 * 1024 * 1024); err != nil {
		return Transfer{}, err
	}
	select {
	case w.slots <- struct{}{}:
	default:
		return Transfer{}, NewError("RATE_LIMITED", "插件调用队列已满")
	}
	defer func() { <-w.slots }()
	token := &callToken{}
	w.tokensMu.Lock()
	if _, exists := w.tokens[id]; exists {
		w.tokensMu.Unlock()
		return Transfer{}, Invalid("requestId 重复")
	}
	if w.Closed() || w.shutdown.Load() {
		w.tokensMu.Unlock()
		return Transfer{}, NewError("RATE_LIMITED", "插件调用不可用")
	}
	w.tokens[id] = token
	w.tokensMu.Unlock()
	defer func() {
		w.tokensMu.Lock()
		delete(w.tokens, id)
		w.tokensMu.Unlock()
	}()
	w.activeCalls.Add(1)
	defer w.activeCalls.Add(-1)
	call := &workerCall{
		id: id, method: method, params: params, budget: budget, userAuth: userAuth,
		deadline: time.Now().Add(budget), token: token, reply: make(chan callOutcome, 1),
	}
	w.inbox <- workerMsg{kind: msgCall, call: call}
	timer := time.NewTimer(budget + 5*time.Second)
	defer timer.Stop()
	select {
	case outcome := <-call.reply:
		return outcome.value, outcome.err
	case <-ctx.Done():
		token.cancelled.Store(true)
		w.wake(workerMsg{kind: msgCancel, cancelID: id})
		return Transfer{}, Cancelled()
	case <-timer.C:
		return Transfer{}, Timeout()
	case <-w.exited:
		return Transfer{}, Internal("插件运行时已停止")
	}
}

func (w *Worker) run() {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	defer close(w.exited)
	w.guard = &engineGuard{}
	var logs *LogBuffer
	if w.logs == nil {
		logs = NewLogs()
	} else {
		logs = w.logs
	}
	eng, err := newEngine(logs, w.guard)
	if err != nil {
		w.ready <- err
		return
	}
	w.engine = eng
	meta, err := eng.inspect(w.source)
	if err != nil {
		w.ready <- err
		w.finishShutdown(nil)
		return
	}
	if meta.ID != w.meta.ID {
		err := Invalid("插件文件与索引身份不一致")
		w.ready <- err
		w.finishShutdown(nil)
		return
	}
	methods, err := eng.install(meta, w.settings, w.endpoint, w.mediaCaps, w.webLogin)
	if err != nil {
		w.ready <- err
		w.finishShutdown(nil)
		return
	}
	w.methods = methods
	w.ready <- nil
	for {
		w.drainInbox()
		if w.shutdown.Load() {
			break
		}
		w.checkActiveDeadline()
		if w.active == nil && len(w.queue) > 0 {
			w.startNext()
		}
		if w.active != nil {
			if err := w.engine.pump(); err != nil {
				w.handlePumpFailure(err)
				continue
			}
			if w.processEngineOutputs() {
				continue
			}
		}
		if w.shutdown.Load() {
			break
		}
		if w.active == nil && len(w.queue) == 0 {
			select {
			case msg := <-w.inbox:
				w.handleMessage(msg)
			case <-time.After(300 * time.Second):
			}
			continue
		}
		var deadlineCh <-chan time.Time
		if w.active != nil {
			wait := time.Until(w.active.call.deadline)
			if wait <= 0 {
				wait = time.Millisecond
			}
			timer := time.NewTimer(wait)
			deadlineCh = timer.C
			select {
			case msg := <-w.inbox:
				timer.Stop()
				w.handleMessage(msg)
			case <-deadlineCh:
			}
			if timer != nil {
				timer.Stop()
			}
		} else {
			select {
			case msg := <-w.inbox:
				w.handleMessage(msg)
			}
		}
	}
	w.finishShutdown(w.engine)
}

func (w *Worker) drainInbox() {
	for {
		select {
		case msg := <-w.inbox:
			w.handleMessage(msg)
		default:
			return
		}
	}
}

func (w *Worker) handleMessage(msg workerMsg) {
	switch msg.kind {
	case msgCall:
		w.queue = append(w.queue, msg.call)
	case msgCancel:
		if w.active != nil && w.active.call.id == msg.cancelID {
			w.guard.cancelled.Store(true)
		}
		w.cancelOwnerTasks(msg.cancelID)
	case msgHostDone:
		w.deliverHost(msg.hostID, msg.response)
	case msgStop:
	}
}

func (w *Worker) deliverHost(hostID, response string) {
	if w.active == nil {
		return
	}
	if _, ok := w.tasks[hostID]; ok {
		delete(w.tasks, hostID)
	}
	if w.engine != nil {
		w.engine.deliver(hostID, response)
	}
}

func (w *Worker) startNext() {
	call := w.queue[0]
	w.queue = w.queue[1:]
	if call.token.cancelled.Load() {
		call.reply <- callOutcome{err: Cancelled()}
		return
	}
	if time.Now().After(call.deadline) {
		call.reply <- callOutcome{err: Timeout()}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	active := &activeCall{call: call, ctx: ctx, cancel: cancel}
	w.active = active
	remaining := time.Until(call.deadline).Milliseconds()
	deadlineMS := uint64(nowMS()) + uint64(max(0, remaining))
	w.guard.cancelled.Store(false)
	if err := w.engine.startCall(call.id, call.method, call.params, deadlineMS); err != nil {
		w.finishActive(callOutcome{err: err})
		return
	}
}

func (w *Worker) checkActiveDeadline() {
	if w.active == nil {
		return
	}
	if w.active.call.token.cancelled.Load() {
		w.engine.cancelCall(w.active.call.id)
		w.engine.native().Clear(w.active.call.id)
		w.finishActive(callOutcome{err: Cancelled()}, true)
		return
	}
	if time.Now().After(w.active.call.deadline) {
		w.engine.cancelCall(w.active.call.id)
		w.engine.native().Clear(w.active.call.id)
		w.finishActive(callOutcome{err: Timeout()}, true)
	}
}

func (w *Worker) finishActive(outcome callOutcome, alreadyCancelled ...bool) {
	if w.active == nil {
		return
	}
	call := w.active.call
	if len(alreadyCancelled) == 0 {
		for hostID, task := range w.tasks {
			if task.owner == call.id {
				task.cancel()
				delete(w.tasks, hostID)
			}
		}
	}
	if w.active.cancel != nil {
		w.active.cancel()
	}
	w.engine.native().Clear(call.id)
	w.active = nil
	select {
	case call.reply <- outcome:
	default:
	}
}

func (w *Worker) processEngineOutputs() bool {
	didWork := false
	finished := w.engine.finished
	w.engine.finished = nil
	for _, item := range finished {
		id, raw := item[0], item[1]
		if w.active == nil || w.active.call.id != id {
			continue
		}
		var envelope struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
			w.finishActive(callOutcome{err: Internal("无效插件结果")})
			didWork = true
			continue
		}
		if envelope.OK {
			var value Transfer
			if err := json.Unmarshal(envelope.Value, &value); err != nil {
				w.finishActive(callOutcome{err: Internal("无效插件数据")})
				didWork = true
				continue
			}
			if err := value.Validate(8 * 1024 * 1024); err != nil {
				w.finishActive(callOutcome{err: err})
				didWork = true
				continue
			}
			w.failures = 0
			w.finishActive(callOutcome{value: value})
		} else {
			var pe PluginError
			if err := json.Unmarshal(envelope.Error, &pe); err != nil {
				pe = *Internal("插件执行失败")
			}
			if w.logs != nil {
				w.logs.Push("error", pe.Message, id, pe.Details)
			}
			w.finishActive(callOutcome{err: &pe})
		}
		didWork = true
	}
	outgoing := w.engine.outgoing
	w.engine.outgoing = nil
	for _, msg := range outgoing {
		if w.active == nil {
			break
		}
		id, _ := msg["id"].(string)
		scope, _ := msg["scope"].(string)
		if scope != "" && scope != w.active.call.id {
			continue
		}
		kind, _ := msg["kind"].(string)
		if kind == "abort" {
			if task, ok := w.tasks[id]; ok {
				task.cancel()
				delete(w.tasks, id)
			}
			continue
		}
		op, _ := msg["op"].(string)
		rawParams, _ := json.Marshal(msg["params"])
		var params Transfer
		if err := json.Unmarshal(rawParams, &params); err != nil {
			w.deliverHostImmediate(id, Transfer{}, Invalid("无效宿主参数"))
			continue
		}
		if err := params.Validate(8 * 1024 * 1024); err != nil {
			w.deliverHostImmediate(id, Transfer{}, err)
			continue
		}
		didWork = true
		w.dispatchHost(op, id, params)
	}
	return didWork
}

func (w *Worker) deliverHostImmediate(id string, value Transfer, err error) {
	response := hostResponse(value, err)
	w.engine.deliver(id, response)
}

func (w *Worker) dispatchHost(op, id string, params Transfer) {
	active := w.active
	if active == nil {
		return
	}
	switch {
	case strings.HasPrefix(op, "storage."):
		if active.call.token.cancelled.Load() {
			w.deliverHostImmediate(id, Transfer{}, Cancelled())
			return
		}
		result, err := w.store.Operation(strings.TrimPrefix(op, "storage."), params)
		w.deliverHostImmediate(id, result, err)
		return
	case strings.HasPrefix(op, "cookies."):
		if active.call.token.cancelled.Load() {
			w.deliverHostImmediate(id, Transfer{}, Cancelled())
			return
		}
		result, err := w.network.Cookies(strings.TrimPrefix(op, "cookies."), params.JSON())
		if err != nil {
			w.deliverHostImmediate(id, Transfer{}, err)
			return
		}
		w.deliverHostImmediate(id, FromJSON(result), nil)
		return
	case op == "webview.open":
		if !w.webLogin || !active.call.userAuth {
			w.deliverHostImmediate(id, Transfer{}, NewError("UNSUPPORTED", "请从账号登录按钮打开网页"))
			return
		}
		w.deliverHostImmediate(id, Transfer{}, NewError("UNSUPPORTED", "当前宿主不支持网页登录"))
		return
	case op == "http":
		taskCtx, cancel := context.WithCancel(active.ctx)
		w.tasks[id] = hostTask{owner: active.call.id, cancel: cancel}
		ref := w.network
		go func() {
			result, err := ref.Fetch(taskCtx, params)
			response := hostResponse(result, err)
			cancel()
			select {
			case w.inbox <- workerMsg{kind: msgHostDone, hostID: id, response: response}:
			case <-w.exited:
			}
		}()
		return
	case op == "sleep":
		ms := int64(0)
		if m := toMap(params.JSON()); m != nil {
			if f := asFloat(m["ms"]); f > 0 {
				ms = int64(min(60000, f))
			}
		}
		taskCtx, cancel := context.WithCancel(active.ctx)
		w.tasks[id] = hostTask{owner: active.call.id, cancel: cancel}
		go func() {
			timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-taskCtx.Done():
			}
			cancel()
			select {
			case w.inbox <- workerMsg{kind: msgHostDone, hostID: id, response: hostResponse(Transfer{T: "null"}, nil)}:
			case <-w.exited:
			}
		}()
		return
	default:
		w.deliverHostImmediate(id, Transfer{}, NewError("UNSUPPORTED", "宿主方法未实现"))
	}
}

func (w *Worker) cancelOwnerTasks(owner string) {
	for hostID, task := range w.tasks {
		if task.owner == owner {
			task.cancel()
			delete(w.tasks, hostID)
		}
	}
}

func (w *Worker) handlePumpFailure(err error) {
	reason := AsPluginError(err)
	userCancelled := false
	if w.active != nil && w.active.call.token.cancelled.Load() {
		reason = Cancelled()
		userCancelled = true
	}
	if reason.Code == "CANCELLED" {
		userCancelled = true
	}
	if w.active != nil {
		w.finishActive(callOutcome{err: reason})
	}
	for _, queued := range w.queue {
		select {
		case queued.reply <- callOutcome{err: Internal("插件运行时已重建")}:
		default:
		}
	}
	w.queue = nil
	for hostID, task := range w.tasks {
		task.cancel()
		delete(w.tasks, hostID)
	}
	if !userCancelled {
		w.failures++
	}
	if w.failures >= 3 {
		fault := Internal("运行时连续故障，已停止；请重试或重新启用插件")
		if w.logs != nil {
			w.logs.Push("error", fault.Message, "", fault.Details)
		}
		w.setFault(fault)
		w.shutdown.Store(true)
		return
	}
	w.rebuildEngine()
}

func (w *Worker) rebuildEngine() {
	if w.engine != nil {
		w.engine.close()
		w.engine = nil
	}
	w.guard = &engineGuard{}
	eng, err := newEngine(w.logs, w.guard)
	if err != nil {
		w.setFault(AsPluginError(err))
		w.shutdown.Store(true)
		return
	}
	meta, err := eng.inspect(w.source)
	if err != nil {
		eng.close()
		w.setFault(AsPluginError(err))
		w.shutdown.Store(true)
		return
	}
	if meta.ID != w.meta.ID {
		eng.close()
		w.setFault(Invalid("插件文件与索引身份不一致"))
		w.shutdown.Store(true)
		return
	}
	methods, err := eng.install(meta, w.settings, w.endpoint, w.mediaCaps, w.webLogin)
	if err != nil {
		eng.close()
		w.setFault(AsPluginError(err))
		w.shutdown.Store(true)
		return
	}
	w.methods = methods
	w.engine = eng
}

func (w *Worker) finishShutdown(eng *Engine) {
	if eng != nil {
		eng.close()
	}
	w.closed.Store(true)
	if w.active != nil {
		w.finishActive(callOutcome{err: Cancelled()})
	}
	for _, queued := range w.queue {
		select {
		case queued.reply <- callOutcome{err: Cancelled()}:
		default:
		}
	}
	w.queue = nil
	for hostID, task := range w.tasks {
		task.cancel()
		delete(w.tasks, hostID)
	}
	w.guardCancelAll()
}

func (w *Worker) StopAndWait(ctx context.Context) error {
	w.Stop()
	select {
	case <-w.exited:
		return nil
	case <-time.After(3 * time.Second):
		return Internal("旧插件尚未停止，请重试更新")
	case <-ctx.Done():
		return Internal("旧插件尚未停止，请重试更新")
	}
}
