"use strict";
const $ = selector => document.querySelector(selector);
const thread = $("#thread"), input = $("#prompt"), form = $("form");
const labels = {
  pending: "待处理", model: "模型生成中", succeeded: "已完成", failed: "执行失败",
  waiting: "等待 Worker", executing: "Python 执行中", recovering: "断连恢复中", cancelled: "已取消"
};
const actions = {
  submitted: "任务已接收", model_started: "请求模型", model_retry: "响应中断，准备重试",
  tool_call: "调用 execute_python", waiting: "等待可用的 Worker", executing: "执行 Python",
  recovering: "等待原 Worker 恢复连接", recovered: "原 Worker 已恢复",
  decision_held: "模型响应已暂存，等待原 Worker 恢复", result: "收到执行结果"
};
const reasons = {
  execution_time_limit: "累计执行时间已用完",
  tool_call_limit: "已达到 8 次工具调用上限", worker_lost: "原 Worker 未能恢复",
  model_protocol: "模型响应格式错误", model_attempt_limit: "模型请求次数已用完",
  model_rejected: "模型服务拒绝了请求", invalid_tool_call: "工具参数无效",
  attachments_unavailable: "当前版本暂不支持附件"
};
let current = "", active, revision = 0;
const streams = new Set();

function add(parent, tag, text = "", className = "") {
  const child = document.createElement(tag);
  child.textContent = text;
  child.className = className;
  parent.append(child);
  return child;
}

async function api(path, body) {
  const response = await fetch("/operator/v1" + path, body === undefined ? {} : {
    method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)
  });
  if (!response.ok) {
    if (response.status === 409) throw Error("当前会话有任务正在进行。");
    throw Error("请求失败（" + response.status + "），请检查服务和输入。");
  }
  return response.json();
}

function notice(error) { $("#notice").textContent = error?.message || ""; }
function status(state) {
  $("#status").textContent = labels[state] || "就绪";
  $("#status").toggleAttribute("data-busy", Boolean(active));
  input.disabled = $("#send").disabled = Boolean(active);
  $("#send").hidden = Boolean(active);
  $("#cancel").hidden = !active;
}
function clock(at) { return new Date(at).toLocaleTimeString("zh-CN", {hour12: false}); }
function bottom() { thread.scrollTop = thread.scrollHeight; }

function showProgress(run, live) {
  const box = add(thread, "details");
  const summary = add(box, "summary");
  const log = add(box, "ol");
  const preview = add(box, "div", "", "preview");
  const key = "events-" + run.id;
  let cursor = "0";
  let lastState = run.state;
  function update(state, reason) {
    lastState = state;
    const note = reason && state !== "cancelled" ? " · " + (reasons[reason] || reason) : "";
    const stats = run.tool_calls ? " · " + run.tool_calls + " 次调用 · " + (run.execution_ns / 1e6).toFixed(0) + " ms" : "";
    summary.textContent = (labels[state] || state) + note + stats + " · 执行记录";
    if (live) status(state);
  }
  function display(e) {
    if (e.type === "model_progress") return;
    if (e.type === "delta") {
      preview.textContent += e.text;
      return;
    }
    preview.textContent = "";
    const what = e.type === "finished" ? labels[e.state] : actions[e.type];
    const row = add(log, "li", clock(e.at) + "  " + (what || e.type));
    if (e.type === "result") {
      const result = JSON.parse(e.text);
      const ms = (result.resource_usage.wall_ns / 1e6).toFixed(1);
      add(row, "small", " · " + result.terminal_reason + " · 退出码 " + result.exit_code + " · " + ms + " ms");
      if (result.stdout) add(row, "pre", result.stdout.trimEnd(), "stdout");
      if (result.stderr) add(row, "pre", result.stderr.trimEnd(), "stderr");
      if (result.truncated) add(row, "small", "仅显示部分输出");
      if (result.output_error) add(row, "small", "输出文件错误 · " + result.output_error);
      for (const file of result.outputs || []) add(row, "div", file.path + " · " + file.size + " B");
    } else if (e.text) add(row, "pre", e.text);
    if (live) update(e.state, e.reason);
  }
  update(run.state, run.reason);
  let timeline = [];
  if (live) {
    try {
      const saved = JSON.parse(sessionStorage.getItem(key));
      if (saved) {
        timeline = saved.timeline.filter(e => e.type !== "delta");
        timeline.forEach(display);
        cursor = saved.cursor;
      }
    } catch { /* Storage can be disabled. Replay from the beginning. */ }
  }
  function watch() {
    const stream = new EventSource("/operator/v1/runs/" + run.id + "/events?after=" + cursor);
    streams.add(stream);
    // A resumed stream can be quiet indefinitely while the Worker is busy.
    stream.onopen = () => {
      if (live && streams.has(stream)) status(lastState);
    };
    stream.onmessage = message => {
      if (!streams.has(stream)) return;
      const e = JSON.parse(message.data);
      const follow = thread.scrollHeight - thread.scrollTop - thread.clientHeight < 90;
      display(e);
      if (e.type === "finished") {
        stream.close();
        streams.delete(stream);
        if (live) {
          try { sessionStorage.removeItem(key); } catch {}
          refresh();
        }
        return;
      }
      if (!live) return;
      if (e.type !== "delta" && e.type !== "model_progress") timeline.push(e);
      try { sessionStorage.setItem(key, JSON.stringify({timeline, cursor: message.lastEventId})); } catch {}
      if (follow) bottom();
    };
    stream.onerror = () => {
      if (!streams.has(stream)) return;
      preview.textContent = "";
      if (live) $("#status").textContent = "重新连接中";
      if (stream.readyState === EventSource.CLOSED) {
        setTimeout(() => { if (streams.has(stream)) refresh(); }, 1500);
      }
    };
  }
  if (live) watch();
  else box.addEventListener("toggle", watch, {once: true});
  box.open = live;
}

async function refresh() {
  const token = ++revision;
  for (const stream of streams) stream.close();
  streams.clear();
  notice();
  try {
    const list = await api("/conversations");
    if (token !== revision) return;
    const selected = list.find(c => c.id === location.hash.slice(1)) || list[0];
    const id = selected?.id || "";
    const path = "/conversations/" + id;
    // A second tab can submit between reads. Only a new trailing input
    // needs a recheck. Older installations also have Messages predating Runs.
    let runs = [], messages = [], byInput, unmatched;
    if (id) {
      for (let attempt = 0; attempt < 2; attempt++) {
        runs = await api(path + "/runs");
        if (token !== revision) return;
        messages = await api(path + "/messages");
        if (token !== revision) return;
        byInput = new Map(runs.map(r => [r.input_id, r]));
        const last = messages.findLast(m => m.role === "user");
        if (!last || byInput.has(last.id) || last.id === unmatched) break;
        if (attempt === 1) throw Error("会话已更新，正在重新加载。");
        unmatched = last.id;
      }
    }
    if (id !== current) input.value = "";
    current = id;
    if (id) history.replaceState(null, "", "#" + id);
    const titles = c => c.title || "新会话 · " + c.id.slice(0, 6);
    $("h1").textContent = selected ? titles(selected) : "新会话";
    $("nav").replaceChildren();
    for (const c of list) {
      const link = add($("nav"), "a", titles(c));
      link.href = "#" + c.id;
      if (c.id === id) link.setAttribute("aria-current", "page");
    }
    thread.replaceChildren();
    active = runs.find(r => !r.finished_at);
    status(active?.state || runs.at(-1)?.state);
    if (!messages.length) {
      add(thread, "div", "这次想完成什么任务？", "welcome");
      add(thread, "p", "提交任务后，可以在这里查看模型响应和执行记录。");
    }
    for (const m of messages) {
      const article = add(thread, "article", "", m.role);
      const meta = add(article, "div", m.role === "user" ? "你" : "最终回答", "meta");
      add(meta, "small", clock(m.created_at));
      add(article, "div", m.content, "content");
      const run = byInput.get(m.id);
      if (run) showProgress(run, run === active);
    }
    bottom();
  } catch (error) {
    if (token !== revision) return;
    notice(error);
    setTimeout(() => { if (revision === token) refresh(); }, 2500);
  }
}

$("#cancel").onclick = async () => {
  if (!active) return;
  const id = active.id;
  $("#cancel").disabled = true;
  try {
    await api("/runs/" + id + "/cancel", {});
    if (active?.id === id) await refresh();
  } catch (error) { notice(error); }
  finally { $("#cancel").disabled = false; }
};
$("#new").onclick = async () => {
  try {
    const c = await api("/conversations", {});
    location.hash = c.id;
  } catch (error) { notice(error); }
};
form.onsubmit = async event => {
  event.preventDefault();
  if (active || !input.value.trim() || $("#send").disabled) return;
  const content = input.value;
  const token = revision;
  $("#send").disabled = true;
  try {
    const id = current || (await api("/conversations", {title: content.trim().slice(0, 42)})).id;
    await api("/conversations/" + id + "/messages", {content});
    if (revision !== token) return;
    input.value = "";
    history.replaceState(null, "", "#" + id);
    await refresh();
  } catch (error) {
    if (token === revision) {
      await refresh();
      notice(error);
    }
  }
};
input.onkeydown = event => {
  if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
    event.preventDefault();
    form.requestSubmit();
  }
};
window.addEventListener("hashchange", () => refresh());
refresh();
