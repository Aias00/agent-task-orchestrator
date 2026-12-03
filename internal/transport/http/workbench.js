"use strict";

const content = document.querySelector("#content");
const statusLine = document.querySelector("#status");
const navigation = document.querySelector("#navigation");
const basePath = navigation.dataset.basePath || "";
const workbenchPath = basePath + "/workbench";
const apiRoot = workbenchPath + "/api/v1";
const writable = navigation.dataset.write === "true";
const stages = {
  triage: "待梳理", development: "开发", review: "审阅",
  business_confirmation: "业务确认", archived: "归档",
};
const inboxKinds = {
  assigned: "指派给我", unassigned: "无人接手", answer: "待回答",
  accept: "待验收", repair: "待修复", mention: "提及我",
};

function el(tag, text, ...children) {
  const node = document.createElement(tag);
  if (text) node.textContent = text;
  node.append(...children.filter(Boolean));
  return node;
}

function styled(tag, css, text, ...children) {
  const node = el(tag, text, ...children);
  node.className = css;
  return node;
}

function button(text, perform) {
  const node = el("button", text);
  node.type = "button";
  node.addEventListener("click", () => run(perform, node));
  return node;
}

function link(text, path) {
  const node = el("a", text);
  node.href = path;
  return node;
}

function group(name, ...children) {
  return el("details", "", el("summary", name), ...children);
}

const key = () => "web-" + crypto.randomUUID();
const enc = encodeURIComponent;
const issuePath = id => "/issues/" + enc(id);
const projectPath = id => "/projects/" + enc(id);
const taskWebPath = id => basePath + "/tasks/" + enc(id);
const taskPath = (issue, root) => issuePath(issue) + "/tasks/" + enc(root);
const csv = s => s.split(",").map(v => v.trim()).filter(Boolean);

function recoveryKey(scope) {
  return "ato-workbench-recovery:" + JSON.stringify([navigation.dataset.principal, apiRoot + scope]) + ":";
}

function recoveryPanel(scope, label, refresh, keep) {
  const prefix = recoveryKey(scope);
  const retry = [];
  for (let n = 0; n < sessionStorage.length; n++) {
    const savedKey = sessionStorage.key(n);
    if (!savedKey?.startsWith(prefix)) continue;
    const {path, method, body, id} = JSON.parse(sessionStorage.getItem(savedKey));
    retry.push(el("p", body.purpose || body.title || body.action || body.operation || id, button(label, async () => {
      const result = await request(path, {method, body, requestID: id, recovery: scope, replay: true, keep});
      await refresh(result);
    })));
  }
  return retry.length ? group("未确认提交", ...retry) : null;
}

async function pendingRequest(method, path, serialized, candidate, fresh, recovery, replay) {
  const scope = JSON.stringify([navigation.dataset.principal, method, apiRoot + path, serialized]);
  const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(scope));
  const digest = [...new Uint8Array(hash)].map(byte => byte.toString(16).padStart(2, "0")).join("");
  const storageKey = "ato-workbench-pending:" + digest;
  const id = (!fresh && !replay && sessionStorage.getItem(storageKey)) || candidate;
  const savedKey = recovery && recoveryKey(recovery) + id;
  if (!replay) sessionStorage.setItem(storageKey, id);
  if (savedKey) sessionStorage.setItem(savedKey, JSON.stringify({path, method, body: JSON.parse(serialized), id}));
  return {id, clear() {
    if (savedKey) sessionStorage.removeItem(savedKey);
    if (sessionStorage.getItem(storageKey) === id) sessionStorage.removeItem(storageKey);
  }};
}

async function request(path, { method = "GET", body, requestID, fresh = false, recovery, replay = false, keep } = {}) {
  const headers = { Accept: "application/json" };
  const serialized = body && JSON.stringify(body);
  if (serialized) headers["Content-Type"] = "application/json";
  const pending = requestID && await pendingRequest(method, path, serialized, requestID, fresh, recovery, replay);
  if (pending) headers["Idempotency-Key"] = pending.id;
  const res = await fetch(apiRoot + path, {
    method, headers, body: serialized, credentials: "same-origin",
  });
  if (res.status === 401) {
    location.reload();
    throw new Error("请重新登录。");
  }
  if (!res.headers.get("Content-Type")?.includes("application/json")) {
    throw new Error(res.status === 404 ? "NOT_FOUND · 操作不可用。" : "请求失败 · HTTP " + res.status);
  }
  const result = await res.json();
  if (!result.ok) {
    const code = result.error.code;
    if (result.data?.rejection || res.status < 500 && !["REQUEST_UNRESOLVED", "EXECUTION_UNKNOWN", "BUSY"].includes(code)) pending?.clear();
    const fields = result.data?.changed_fields?.join("、");
    const revision = result.data?.current?.revision;
    throw new Error(code + " · " + result.error.message +
      (revision ? " 当前修订 " + revision + "。" : "") + (fields ? " 已变更 " + fields + "。" : ""));
  }
  if (!keep?.(result.data)) pending?.clear();
  return result.data;
}

async function optional(path, fallback) {
  try {
    return await request(path);
  } catch (error) {
    if (/^(NOT_FOUND|FORBIDDEN) · /.test(error.message)) return fallback;
    throw error;
  }
}

async function run(perform, control) {
  statusLine.textContent = "";
  if (control) control.disabled = true;
  try {
    await perform();
  } catch (error) {
    statusLine.textContent = error.message;
  } finally {
    if (control) control.disabled = false;
  }
}

function form(fields, caption, perform, freshCaption = "") {
  const node = el("form");
  const submit = styled("button", "primary", caption);
  submit.type = "submit";
  node.append(...fields.filter(Boolean), submit);
  if (freshCaption) {
    const fresh = el("button", freshCaption);
    fresh.type = "submit";
    fresh.value = "fresh";
    node.append(fresh);
  }
  node.addEventListener("submit", event => {
    event.preventDefault();
    const values = new FormData(node);
    const fresh = event.submitter?.value === "fresh";
    run(() => perform(values, key(), fresh), event.submitter || submit);
  });
  return node;
}

function field(label, name, value = "", type = "text", required = true) {
  const input = el(type === "textarea" ? "textarea" : "input");
  if (type !== "textarea") input.type = type;
  input.name = name;
  if (type === "checkbox") input.checked = Boolean(value);
  else input.value = value;
  input.required = type !== "checkbox" && required;
  return styled("label", type === "checkbox" ? "inline" : "", label, input);
}

function select(label, name, options, chosen = "") {
  const input = el("select");
  input.name = name;
  for (const [value, text] of options) {
    const option = el("option", text);
    option.value = value;
    option.selected = chosen === value;
    input.append(option);
  }
  return el("label", label, input);
}

function workspaceOptions(workspaces) {
  return workspaces.map(w => [w.id, w.name]);
}

function query(values) {
  const params = new URLSearchParams();
  for (const [name, value] of Object.entries(values)) if (value) params.set(name, value);
  return "?" + params.toString();
}

let screenEpoch = 0;
function show(render, ...args) {
  const epoch = ++screenEpoch;
  const panel = el("section");
  content.replaceChildren(panel);
  return render(panel, ...args).catch(error => {
    if (epoch === screenEpoch) throw error;
  });
}

async function inbox(panel, kind = "", showSnoozed = false) {
  const list = el("div");
  panel.append(el("h2", "等我处理"),
    form([select("待办类型", "kind", [["", "全部"], ...Object.entries(inboxKinds)], kind),
      field("显示已稍后提醒", "snoozed", showSnoozed, "checkbox")], "筛选",
    f => show(inbox, f.get("kind"), f.has("snoozed"))), navigation.dataset.automation === "true" ? wakeupsPanel() : null, list);
  const page = async (cursor = "") => {
    const found = await request("/me/inbox" + query({ kind, cursor, include_snoozed: showSnoozed }));
    for (const item of found.items) {
      const open = () => openIssue(item.issue_id, Boolean(item.repair));
      const card = el("article", "", el("h3", item.title), el("p", inboxKinds[item.kind]));
      if (item.repair) card.append(el("p", item.repair.request.reason));
      card.append(button(item.repair ? "查看退修提案" : "打开事项", open));
      if (item.task_id) {
        const url = taskWebPath(item.task_id);
        const question = enc(item.question_id || "");
        card.append(" ", link("打开任务", question ? url + "?question=" + question + "#" + question : url));
      }
      if (writable) {
        const until = item.snoozed_until ? "0001-01-01T00:00:00Z" : new Date(Date.now() + 3600000).toISOString();
        card.append(" ", button(item.snoozed_until ? "恢复提醒" : "一小时后提醒", async () => {
          await request("/me/inbox/snooze", { method: "POST", requestID: key(), body: { issue_id: item.issue_id, until } });
          await show(inbox, kind, showSnoozed);
        }));
      }
      list.append(card);
    }
    if (!cursor && !found.items.length && !found.has_more) list.append(el("p", "当前没有待办。"));
    if (found.has_more) more(list, () => page(found.next_cursor));
  };
  await page();
}

function more(parent, load) {
  const next = button("加载更多", async () => {
    await load();
    next.remove();
  });
  parent.append(next);
}

async function projects(panel) {
  const [workspaces, available] = await Promise.all([request("/workspaces"), request("/projects")]);
  panel.append(el("h2", "项目"));
  const grid = styled("div", "cards");
  for (const project of available) {
    const workspace = workspaces.find(w => w.id === project.workspace_id);
    grid.append(el("article", "", el("h3", project.name), styled("p", "muted", workspace?.name),
      button("打开项目", () => openProject(project))));
  }
  panel.append(grid);
  if (!writable) return;
  panel.append(group("新建工作区", form([field("名称", "name")], "创建", async (f, requestID) => {
    await request("/workspaces", { method: "POST", requestID, body: { name: f.get("name") } });
    await show(projects);
  })));
  if (workspaces.length) {
    panel.append(group("新建项目", form([select("工作区", "workspace", workspaceOptions(workspaces)),
      field("项目名称", "name"), field("仓库别名，以逗号分隔", "repos", "", "text", false)], "创建",
    async (f, requestID) => {
      const p = await request("/projects", { method: "POST", requestID, body: {
        workspace_id: f.get("workspace"), name: f.get("name"), repositories: csv(f.get("repos")),
      }});
      await openProject(p);
    })));
  }
}

async function projectDetail(panel, project, filter = { layout: "list" }) {
  const path = projectPath(project.id);
  const filters = [
    select("视图", "layout", [["list", "列表"], ["board", "看板"], ["dependencies", "执行依赖图"]], filter.layout),
    field("搜索标题或目标", "search", filter.search, "search", false),
    select("阶段", "stage", [["", "所有阶段"], ...Object.entries(stages)], filter.stage),
    field("经办人", "assignee", filter.assignee, "text", false),
  ];
  panel.append(el("h2", project.name), form(filters, "应用筛选", f => show(projectDetail, project, Object.fromEntries(f))));
  panel.append(insightsPanel(path));
  const [saved, members, templates] = await Promise.all([
    optional(path + "/views", { items: [] }), optional(path + "/members", []), optional(path + "/templates", { items: [] }),
  ]);
  panel.append(teamProjectPanel(project, Boolean(members.length)));
  if (members.length) {
    if (navigation.dataset.automation === "true") panel.append(triggerPanel(project));
    if (navigation.dataset.resources === "true") panel.append(resourcePanel(project));
  }
  if (saved.items.length) {
    panel.append(styled("div", "toolbar", "", ...saved.items.map(v => button(v.name, () => show(projectDetail, project, v)))));
  }
  if (writable && members.length) {
    panel.append(group("保存视图", form([field("视图名称", "name", filter.name)], "保存", async (f, requestID) => {
      const view = { layout: filter.layout, stage: filter.stage, search: filter.search, assignee: filter.assignee, name: f.get("name") };
      if (filter.id) Object.assign(view, { id: filter.id, revision: filter.revision });
      const savedView = await request(path + "/views", { method: "POST", requestID, body: { view } });
      await show(projectDetail, project, savedView);
    })));
    panel.append(group("新建事项", form([field("标题", "title"), field("目标", "objective", "", "textarea")],
      "创建或重试", async (f, requestID, fresh) => {
        const issue = await request(path + "/issues", { method: "POST", requestID, fresh, recovery: path, body: Object.fromEntries(f) });
        await openIssue(issue.id);
      }, "另建独立事项"), recoveryPanel(path, "继续原建单", issue => openIssue(issue.id))));
    panel.append(group("成员", el("ul", "", ...members.map(m => el("li", m.principal + " · " + m.role))),
      form([field("主体 ID", "principal"), select("角色", "role", [["member", "成员"], ["guest", "访客"], ["admin", "管理员"]]),
        field("启用", "active", true, "checkbox")], "保存成员", async (f, requestID) => {
        await request(path + "/members", { method: "POST", requestID, body: { principal: f.get("principal"), role: f.get("role"), active: f.has("active") } });
        await show(projectDetail, project, filter);
      })));
    panel.append(group("项目模板", ...templates.items.map(t => el("article", "", el("h3", t.name + " · v" + t.version),
      button("使用模板创建草稿", () => show(drafts, project.id, t)), templateForm(project, t))),
      templateForm(project)));
  }
  const issueList = styled("div", filter.layout === "board" ? "columns board" : "cards");
  const columns = {};
  if (filter.layout === "board") {
    for (const [stage, label] of Object.entries(stages)) {
      columns[stage] = el("section", "", el("h3", label));
      issueList.append(columns[stage]);
    }
  }
  const selected = new Map();
  let priorBatch;
  let pendingItems;
  if (writable && members.length) {
    panel.append(form([select("批量移动到", "stage", Object.entries(stages))], "应用到所选事项", async f => {
      if (!selected.size) throw new Error("请选择事项。");
      const selection = JSON.stringify([[...selected], f.get("stage")]);
      if (selection !== priorBatch) {
        pendingItems = [...selected].map(([issue_id, revision]) =>
          ({ issue_id, revision, request_id: key(), patch: { stage: f.get("stage") } }));
        priorBatch = selection;
      }
      const items = pendingItems;
      const result = await request("/issues/batch", { method: "POST", body: { items } });
      await show(projectDetail, project, filter);
      statusLine.textContent = result.map((r, i) => items[i].issue_id + " · " + (r.ok ? "已更新" : r.error.code)).join("；");
    }));
  }
  panel.append(issueList);
  const page = async (cursor = "") => {
    const data = await request("/issues" + query({ project_id: project.id, cursor, search: filter.search, assignee: filter.assignee, stage: filter.stage }));
    for (const issue of data.items) {
      const card = el("article", "", el("h3", issue.title),
        styled("p", "muted", [stages[issue.stage], issue.assignee, issue.priority].filter(Boolean).join(" · ")),
        button("查看事项", () => openIssue(issue.id)));
      if (writable && members.length) {
        const choose = field("选择", "select", false, "checkbox");
        choose.querySelector("input").addEventListener("change", event => {
          if (event.target.checked) selected.set(issue.id, issue.revision);
          else selected.delete(issue.id);
        });
        card.append(choose);
      }
      if (filter.layout === "dependencies") {
        const links = await request(issuePath(issue.id) + "/task-links");
        for (const item of links) {
          const view = await optional(taskPath(issue.id, item.root_task_id), null);
          if (view) card.append(graph(view));
        }
      }
      (columns[issue.stage] || issueList).append(card);
    }
    if (!cursor && !data.items.length) issueList.append(el("p", "没有符合条件的事项。"));
    if (data.has_more) more(panel, () => page(data.next_cursor));
  };
  await page();
}

function templateForm(project, current) {
  const repoChoices = project.repositories.map(repo => [repo, repo]);
  if (navigation.dataset.localTasks === "true") repoChoices.unshift(["", "普通任务"]);
  return form([field("模板名称", "name", current?.name), field("目标", "objective", current?.objective, "textarea"),
    select("仓库", "repo", repoChoices, current?.repo),
    field("节点", "node", current?.node, "text", false),
    field("任务规范 JSON", "spec", current ? JSON.stringify(current.spec, null, 2) : "", "textarea")],
  current ? "保存新版本" : "新建模板", async (f, requestID) => {
    const template = { name: f.get("name"), objective: f.get("objective"), repo: f.get("repo"), spec: JSON.parse(f.get("spec")) };
    if (f.get("node")) template.node = f.get("node");
    if (current) Object.assign(template, { id: current.id, version: current.version });
    await request(projectPath(project.id) + "/templates", { method: "POST", requestID, body: { template } });
    await show(projectDetail, project);
  });
}

function graph(view) {
  const names = new Map(view.members?.map(row => [row.task_id, row.name || row.kind]) || []);
  const wiring = view.edges || [];
  const result = el("div");
  for (const row of view.members || []) {
    const inputs = wiring.filter(edge => edge.to === row.task_id).map(edge => names.get(edge.from) || edge.from);
    const caption = inputs.length ? inputs.join(" + ") + " → " : "";
    result.append(styled("p", "edge", caption + (row.name || row.kind) + " · " + row.status +
      (row.blocked_by?.length ? " · " + row.blocked_by.map(d => d.reason).join("、") : "")));
  }
  return result;
}

async function issueDetail(panel, id, showRepair = false) {
  const path = issuePath(id);
  const issue = await request(path);
  panel.append(el("h2", issue.title), styled("p", "body", issue.objective),
    styled("p", "muted", [stages[issue.stage], issue.assignee, issue.priority, issue.due, ...(issue.labels || [])].filter(Boolean).join(" · ")));
  const members = await optional(projectPath(issue.project_id) + "/members", []);
  panel.append(insightsPanel(path));
  const edit = writable && members.length;
  if (edit) issueForms(panel, issue, members);
  const tasks = el("section", "", el("h3", "任务、依赖与证据"));
  const events = el("section", "", el("h3", "时间线"));
  const history = el("div");
  const sources = styled("div", "columns");
  const addEvent = (entry, at) => {
    const time = Date.parse(at);
    entry.dataset.time = String(time);
    const next = [...history.children].find(candidate => Number(candidate.dataset.time) > time);
    if (next) history.insertBefore(entry, next);
    else history.append(entry);
  };
  events.append(sources, history);
  panel.append(tasks, events);
  const links = await request(path + "/task-links");
  if (members.length && links.length) {
    const team = issueWorkflowPanel(issue);
    panel.insertBefore(team, tasks);
    if (showRepair) team.open = true;
  }
  const primary = links.filter(item => item.primary);
  if (edit && primary.length) {
    tasks.append(group("登记外部交付", form([
      select("任务", "task_id", primary.map(item => [item.root_task_id, item.purpose])),
      field("结果链接", "url", "", "url", false),
      field("错误", "error", "", "textarea", false),
    ], "登记", async (f, requestID) => {
      await request(path + "/deliveries", {method: "POST", requestID, body: {
        revision: issue.revision, task_id: f.get("task_id"), url: f.get("url") || undefined, error: f.get("error") || undefined,
      }});
      await openIssue(issue.id);
    })));
  }
  if (links.length && navigation.dataset.automation === "true") panel.insertBefore(gitPanel(issue), events);
  if (!links.length) tasks.append(el("p", "尚无可见的任务。"));
  for (const item of links) {
    const view = await optional(taskPath(id, item.root_task_id), null);
    if (!view) continue;
    const block = el("article", "", el("h3", item.purpose), parentTaskOverview(issue, item, view), graph(view));
    for (const row of [view.task, ...(view.members || [])]) {
      block.append(taskRow(issue, item, row, Boolean(members.length), row === view.task ? view.details : null, view.personal_actions));
      if (row.kind !== "parent") sources.append(executionTimeline(taskPath(id, item.root_task_id), item.root_task_id, row, addEvent));
    }
    tasks.append(block);
  }
  const subscriptionPath = path + "/subscription";
  let subscription = await optional(subscriptionPath, null);
  let cursor = "";
  let loading = false;
  let timer;
  const next = button("加载更多", () => page(false));
  const follow = button("", async () => {
    subscription = await request(subscriptionPath, {method: "POST", requestID: key(), body: {active: !subscription.active}});
    renderSubscription();
    schedule();
  });
  const renderSubscription = () => { follow.textContent = subscription.active ? "取消订阅" : "订阅事项"; };
  const schedule = (delay = 3000) => {
    clearTimeout(timer);
    if (subscription?.active && panel.isConnected) timer = setTimeout(() => run(() => page(true)), delay);
  };
  const page = async subscribed => {
    if (loading || !panel.isConnected) {
      schedule();
      return;
    }
    loading = true;
    let delay;
    try {
      const timeline = await request((subscribed ? subscriptionPath + "/events" : path + "/timeline") + query({cursor}));
      if (!panel.isConnected) return;
      for (const event of timeline.items) addEvent(eventRow(issue, event), event.at);
      cursor = timeline.next_cursor || cursor;
      next.hidden = !timeline.has_more;
      if (timeline.has_more) delay = 0;
    } catch (error) {
      if (subscribed && /^(NOT_FOUND|FORBIDDEN) · /.test(error.message)) {
        subscription.active = false;
        follow.disabled = true;
      }
      throw error;
    } finally {
      loading = false;
      schedule(delay);
    }
  };
  if (subscription) {
    renderSubscription();
    events.prepend(follow);
  }
  events.append(next);
  await page(false);
}

const unknown = value => value ?? "未知";
const formatMoney = (currency, amount) => currency + " " + amount.toLocaleString("zh-CN", { maximumSignificantDigits: 8 });
const runtimeEventNames = {
  worker_started: "执行开始", worker_dispatch_open: "派发已登记", worker_dispatch_resolved: "派发已核对",
  worker_finished: "执行结束", worker_failure_evidence: "执行失败", runtime_incident: "运行故障",
  checks_finished: "检查结束", checks_snapshot_changed: "检查结果更新", review_turn_recorded: "审阅回执",
  task_input_snapshot: "输入快照", task_input_offer: "已提供输入", native_input_ack: "执行端确认输入",
  worker_input_provided: "已提供输入", task_input_covered: "产物覆盖输入", runtime_reconciliation: "运行状态核对",
  native_turn_started: "会话执行开始", native_turn_terminal: "会话执行结束",
};

function insightsPanel(path) {
  const output = el("div");
  const load = async (filters, cursor = "") => {
    const report = await request(path + "/insights" + query({ ...filters, cursor }));
    const page = el("section");
    const summary = report.summary;
    page.append(el("p", "运行 " + summary.runs + " · 失败 " + summary.failed_runs + " · 故障事件 " + summary.incident_events),
      el("p", "已计量输入 " + summary.observed_input_tokens + " · 输出 " + summary.observed_output_tokens +
        " · 输入或输出缺失 " + summary.unknown_usage_runs + " · 成本未知 " + summary.unknown_cost_runs));
    for (const [label, values] of [["已记录费用", summary.observed_native_cost], ["预估费用", summary.estimated_cost]]) {
      if (values) page.append(el("p", label + " · " + Object.entries(values).map(([c, v]) => formatMoney(c, v)).join("、") +
        (label === "预估费用" ? " · 价目 " + report.price_version : "")));
    }
    if (report.incomplete || report.has_more) {
      page.append(styled("p", "muted", "汇总覆盖当前读取的记录。部分任务还可续读，或其运行证据暂不可用。"));
    }
    const states = Object.entries(report.visible_task_states);
    if (states.length) page.append(el("p", "可见任务 · " + states.map(([state, count]) => state + " " + count).join(" · ")));
    if (report.node_capacity === null && path.startsWith("/projects/")) {
      page.append(styled("p", "muted", "节点容量未知。"));
    }
    for (const n of report.node_capacity || []) {
      page.append(el("p", n.node_id + " · " + (n.current && n.ready ? "可调度" : "不可调度") + " · 可用 " +
        unknown(n.available) + " / " + n.slots + " · 保留 " + unknown(n.reserved) +
        " · 最近核验 " + (n.observed_at ? new Date(n.observed_at).toLocaleString() : "未知")));
    }
    if (Object.keys(report.agents).length) {
      page.append(group("按 Agent 汇总", ...Object.entries(report.agents).map(([agent, s]) =>
        el("p", (agent || "未记录 Agent") + " · 运行 " + s.runs + " · 失败 " + s.failed_runs +
          " · 已计量输入 " + s.observed_input_tokens + " · 输出 " + s.observed_output_tokens))));
    }
    for (const row of report.tasks) {
      if (row.evidence_unavailable) page.append(styled("p", "muted", row.task_id + " · " + row.evidence_unavailable));
      if (row.next_run_cursor !== undefined) {
        const task = taskPath(row.issue_id, row.root_task_id);
        const child = row.task_id === row.root_task_id ? "" : row.task_id;
        const rest = el("div");
        const read = async cursor => {
          const result = await request(task + query({ operation: "evidence", section: "run_usage", child_task_id: child, cursor }));
          rest.append(...result.runs.filter(r => (!filters.run_id || r.run_id === filters.run_id) &&
            (!filters.agent || r.agent === filters.agent || r.provider === filters.agent || [r.provider, r.model].filter(Boolean).join("/") === filters.agent))
            .map(r => insightRunCard({ ...r, task_id: row.task_id })));
          if (result.next_cursor !== null) more(rest, () => read(result.next_cursor));
        };
        more(rest, () => read(row.next_run_cursor));
        page.append(group("更多运行 · " + row.task_id, rest));
      }
    }
    page.append(styled("div", "cards", "", ...report.runs.map(insightRunCard)));
    output.append(page);
    if (report.has_more) more(output, () => load(filters, report.next_cursor));
  };
  const loadFresh = async filters => {
    output.replaceChildren();
    await load(filters);
  };
  return group("运行、用量与故障",
    form([field("Agent（名称/版本、provider/model 或 unknown）", "agent", "", "text", false),
      field("运行 ID", "run_id", "", "text", false)], "查看用量", f => loadFresh(Object.fromEntries(f))), output);
}

function insightRunCard(r) {
  const price = r.native_cost !== null && r.native_cost !== undefined
    ? formatMoney(r.currency, r.native_cost)
    : r.estimate ? formatMoney(r.estimate.currency, r.estimate.amount) + " · 估算 · " + r.estimate.price_version : "未知";
  return el("article", "", el("h3", r.agent === "unknown" ? "未记录 Agent" : r.agent || [r.provider, r.model].filter(Boolean).join("/") || "未记录 Agent"),
    link(r.task_id, taskWebPath(r.task_id)), el("p", [r.run_id, r.provider, r.model].filter(Boolean).join(" · ")),
    el("p", [r.state, r.failure].filter(Boolean).join(" · ")),
    el("p", "输入 " + unknown(r.input_tokens) + " · 输出 " + unknown(r.output_tokens) +
      " · 缓存读 " + unknown(r.cache_read_tokens) + " · 缓存写 " + unknown(r.cache_write_tokens)),
    r.total_tokens != null || r.reasoning_tokens != null
      ? el("p", "报告总量 " + unknown(r.total_tokens) + " · 推理 " + unknown(r.reasoning_tokens)) : null,
    el("p", "成本 " + price + " · 耗时 " + (r.elapsed_seconds == null ? "未知" : Math.round(r.elapsed_seconds) + " 秒") +
      " · 故障事件 " + r.incident_events));
}

function executionTimeline(path, root, row, addEvent) {
  const child = row.task_id === root ? "" : row.task_id;
  const feedback = styled("p", "muted");
  let cursor = "";
  const read = async () => {
    const hostPage = await request(path + query({ operation: "evidence", section: "execution_timeline", child_task_id: child, cursor }));
    for (const event of hostPage.events) {
      const caption = runtimeEventNames[event.kind] || event.kind;
      addEvent(el("article", "", el("h3", caption), link(row.name || row.task_id, taskWebPath(row.task_id)),
        styled("p", "muted", [new Date(event.at).toLocaleString(), event.run_id].filter(Boolean).join(" · "))), event.at);
    }
    cursor = String(hostPage.next_cursor);
    feedback.textContent = hostPage.has_more ? "还有记录可读取。" : hostPage.events.length ? "已读取到当前记录。" : "没有新记录。";
    update.textContent = hostPage.has_more ? "加载更多" : "从上次位置更新";
  };
  const update = button("读取执行时间线", read);
  return group("执行时间线 · " + (row.name || row.task_id), feedback, update);
}

function issueForms(parent, issue, members) {
  const path = issuePath(issue.id);
  const update = (suffix, action, method = "POST") => async (f, requestID) => {
    await request(path + suffix, { method, requestID, body: { revision: issue.revision, ...action(f) } });
    await openIssue(issue.id);
  };
  const active = members.filter(m => m.active);
  parent.append(
    group("编辑事项", form([
      field("标题", "title", issue.title), field("目标", "objective", issue.objective, "textarea"),
      select("阶段", "stage", Object.entries(stages), issue.stage), field("优先级", "priority", issue.priority, "text", false),
      field("期限", "due", issue.due, "date", false), field("标签，以逗号分隔", "labels", issue.labels?.join(","), "text", false),
    ], "保存", update("", f => ({ patch: { ...Object.fromEntries(f), labels: csv(f.get("labels")) } }), "PATCH"))),
    group("指派", form([select("经办人", "principal", [["", "未指派"], ...active.filter(m => m.role !== "guest").map(m => [m.principal, m.principal])], issue.assignee),
      field("原因", "reason")], "指派", update("/assignments", f => Object.fromEntries(f)))),
    group("评论与附件", form([field("评论", "text", "", "textarea"), field("提及的主体 ID，以逗号分隔", "mentions", "", "text", false),
      field("附件名称", "name", "", "text", false), field("附件文本", "attachment", "", "textarea", false),
      field("Git 仓库别名", "git_repo", "", "text", false), field("完整 Git 提交 ID", "git_commit", "", "text", false),
      field("提交中的文件路径", "git_path", "", "text", false)],
    "发表评论", update("/comments", f => {
      const attachments = [];
      if (f.get("git_commit") || f.get("git_repo") || f.get("git_path")) {
        attachments.push({ name: f.get("name"), git: { repo: f.get("git_repo"), commit: f.get("git_commit"), path: f.get("git_path") } });
      } else if (f.get("name") || f.get("attachment")) {
        attachments.push({ name: f.get("name"), text: f.get("attachment") });
      }
      return { text: f.get("text"), mentions: csv(f.get("mentions")), attachments };
    }))),
    group("关联事项", form([field("目标事项 ID", "related_issue_id")], "关联", update("/relationships", f => Object.fromEntries(f)))),
    group("分享给访客", form([field("访客主体 ID", "principal"), field("启用分享", "active", true, "checkbox")],
      "保存分享", update("/shares", f => ({ principal: f.get("principal"), active: f.has("active") })))),
    group("关联已有任务", form([field("根任务 ID", "task_id"), field("用途", "purpose"), field("作为主事项", "primary", true, "checkbox"),
      field("明确共享证据", "share", false, "checkbox")], "关联", update("/task-links", f => ({
        task_id: f.get("task_id"), purpose: f.get("purpose"), primary: f.has("primary"), share: f.has("share"),
      })))),
    group("派发任务", dispatchForm(issue), recoveryPanel(issuePath(issue.id) + "/dispatches", "继续原派发",
      result => showDispatchReceipt(issue, result))),
    recoveryPanel(issuePath(issue.id) + "/task-actions", "继续原任务操作", () => openIssue(issue.id)),
  );
}

function eventRow(issue, event) {
  const types = {
    "issue.created": "创建", "issue.updated": "更新", "issue.assigned": "指派",
    "issue.commented": "评论", "issue.delivery_recorded": "外部交付", "issue.related": "关联事项", "issue.task_linked": "关联任务",
    "issue.task_input_add": "补充执行材料", "issue.task_answer": "回答", "issue.task_resume": "恢复",
    "issue.task_accept": "验收决定", "issue.dispatch_queued": "待派发", "issue.dispatch_accepted": "已受理", "issue.dispatch_denied": "派发被拒绝",
  };
  const card = el("article", "", el("h3", types[event.kind] || event.kind),
    styled("p", "muted", [event.actor, event.at, "修订 " + event.revision].join(" · ")));
  if (event.delivery) {
    if (event.delivery.url && /^https?:\/\//.test(event.delivery.url)) card.append(link("打开产物", event.delivery.url));
    if (event.delivery.error) card.append(styled("p", "body", event.delivery.error));
  }
  if (event.task_effect) {
    const e = event.task_effect;
    card.append(el("p", [e.state, e.task_id, e.run_id, e.product_id, e.command_id,
      e.input_revision ? "输入修订 " + e.input_revision : ""].filter(Boolean).join(" · ")));
  }
  if (event.reason) card.append(el("p", [event.from || "未指派", event.to || "未指派", event.reason].join(" · ")));
  if (event.related_issue_id) card.append(button("打开关联事项", () => openIssue(event.related_issue_id)));
  if (event.dispatch_id) card.append(dispatchReceiptPanel(issue, event.dispatch_id));
  if (event.comment) {
    card.append(styled("p", "body", event.comment.text));
    if (event.comment.mentions?.length) card.append(el("p", event.comment.mentions.map(p => "@" + p).join(" ")));
    for (const file of event.comment.attachments || []) {
      const attachment = issuePath(issue.id) + "/attachments/" + enc(file.id);
      card.append(styled("div", "toolbar", "",
        button("预览 " + file.name, async () => {
          const data = await request(attachment);
          card.append(el("pre", data.text), styled("p", "muted", data.sha256));
        }),
        button("下载 " + file.name, async () => {
          const data = await request(attachment);
          const url = URL.createObjectURL(new Blob([data.text || ""], { type: "text/plain;charset=utf-8" }));
          const download = link(data.name, url);
          download.download = data.name;
          download.click();
          setTimeout(() => URL.revokeObjectURL(url), 1000);
        })));
    }
  }
  return card;
}

function taskRow(issue, item, row, member, details, personal) {
  const path = taskPath(issue.id, item.root_task_id);
  const child = row.task_id === item.root_task_id ? "" : row.task_id;
  const controls = new Set(row.next_actions?.map(action => action.operation));
  const section = el("section", "", el("h3", row.name || row.kind),
    link(row.task_id, taskWebPath(row.task_id)),
    el("p", [row.status, row.reason, row.responsible, row.run_id, row.evidence_at].filter(Boolean).join(" · ")));
  section.id = "workbench-member-" + row.task_id;
  section.tabIndex = -1;
  if (personal && child) {
    const current = operation => personal.items.some(action => action.task_id === row.task_id && action.operation === operation && action.freshness === "current");
    if (!current("answer")) controls.delete("answer");
    if (!current("accept")) controls.delete("accept");
    if (row.status === "unknown" || personal.missing_sources?.some(gap => gap.task_id === row.task_id &&
      ["source_unavailable", "source_binding_unavailable", "checkpoint_stale"].includes(gap.code))) controls.delete("resume");
  }
  if (row.foreground_closure) section.append(el("p", [
    "操作者接管记录", row.foreground_closure.receipt_id, row.foreground_closure.delivery_commit,
  ].join(" · ")));
  if (row.quota) section.append(el("p", [
    "配额 " + row.quota.provider, row.quota.code, row.quota.earliest_resume_at && "最早恢复 " + row.quota.earliest_resume_at,
    row.quota.authorization, row.quota.recovery, row.quota.resumed_run_id,
  ].filter(Boolean).join(" · ")));
  if (row.product) section.append(el("p", [row.product.product_id, row.product.commit].filter(Boolean).join(" · ")));
  if (member && item.primary) section.append(channelPanel(row));
  if (row.inputs) section.append(el("p", [
    "材料已存储修订 " + row.inputs.stored_revision,
    row.inputs.selected_revision != null && "已选取 " + row.inputs.selected_revision,
    row.inputs.prepared_revision != null && "已准备 " + row.inputs.prepared_revision,
    row.inputs.native_offered_revision != null && "原生投递修订 " + row.inputs.native_offered_revision,
    row.inputs.native_ack_revision != null && "执行端已确认修订 " + row.inputs.native_ack_revision,
    "已覆盖 " + (row.inputs.coverage?.revision ?? "未知"),
    row.inputs.native_delivery_state || row.inputs.delivery_mode,
  ].filter(Boolean).join(" · ")));
  section.append(styled("div", "toolbar", "", ...[["evidence", "验收证据"], ["diff", "变更差异"], ["reviews", "审阅记录"]].map(([op, text]) =>
    button(text, async () => {
      const data = await request(path + query({ child_task_id: child, operation: op }));
      section.append(group(text, el("pre", JSON.stringify(data, null, 2))));
      section.lastElementChild.open = true;
    }))));
  if (row.kind !== "parent") section.append(attemptReviewPanel(issue, item, row, child, writable && member && item.primary));
  if (child) section.append(productHistoryPanel(issue, child, item, row.repo));
  if (details?.stored_inputs?.length) {
    section.append(group("已存储材料", ...details.stored_inputs.map(r =>
      el("p", ["修订 " + r.revision, r.input_id, r.actor,
        r.withdraw_input_id && "撤回 " + r.withdraw_input_id,
        r.supersedes_input_id && "替代 " + r.supersedes_input_id].filter(Boolean).join(" · ")))));
  }
  if (details?.input_receipts?.length) {
    section.append(group("输入回执", ...details.input_receipts.map(r =>
      el("p", [r.stage, r.rejection, "修订 " + r.revision, r.run_id, r.current_run ? "当前运行" : "历史运行"].filter(Boolean).join(" · ")))));
  }
  const execute = (operation, args) => async (f, requestID) => {
    await request(path + "/actions", { method: "POST", requestID, recovery: issuePath(issue.id) + "/task-actions", body: {
      child_task_id: child || undefined, operation, arguments: args(f),
    }});
    await openIssue(issue.id);
  };
  if (member && item.primary) {
    if (writable && row.product?.continuation_ready && row.run_id) {
      section.append(group("基于该产物续办", dispatchForm(issue, {
        target: { task_id: item.root_task_id, child_task_id: child || undefined },
        run_id: row.run_id, product_id: row.product.product_id, generation: row.generation ?? 0,
      }, row.repo)));
    }
    const actions = styled("div", "actions");
    for (const question of row.questions || []) {
      if (controls.has("answer") && (!personal || !child || personal.items.some(action =>
        action.task_id === row.task_id && action.item_id === question.question_id && action.occurrence_id === question.occurrence_id &&
        action.operation === "answer" && action.freshness === "current"))) {
        actions.append(group("回答问题", link(question.text || question.question_id, taskWebPath(row.task_id) + "?question=" + enc(question.question_id)),
          form([field("回答", "answer", "", "textarea")], "提交回答",
            execute("answer", f => ({ answer: f.get("answer"), question_id: question.question_id, occurrence_id: question.occurrence_id })))));
      }
    }
    if (writable && row.kind !== "parent" && !row.stop_requested && ["queued", "pending", "waiting_input", "blocked", "running"].includes(row.status)) {
      actions.append(group("补充执行材料", form([field("材料", "text", "", "textarea"), field("替代的材料 ID（可选）", "supersedes_input_id", "", "text", false)], "保存材料",
        execute("input_add", f => ({ text: f.get("text"), supersedes_input_id: f.get("supersedes_input_id") || undefined }))),
        form([field("待撤回的材料 ID", "withdraw_input_id")], "撤回材料",
          execute("input_add", f => ({ withdraw_input_id: f.get("withdraw_input_id") })))));
    }
    if (controls.has("resume")) actions.append(form([], "恢复任务", execute("resume", () => ({
      expected_binding: { run_id: row.run_id, generation: row.generation, control_epoch: row.control_epoch },
    }))));
    if (controls.has("accept") && row.acceptance && (!personal || !child || personal.items.some(action =>
      action.task_id === row.task_id && action.item_id === row.acceptance.product_id && action.occurrence_id === row.acceptance.occurrence_id &&
      action.operation === "accept" && action.freshness === "current"))) {
      actions.append(form([field("验收说明", "evidence", "", "textarea")], "确认验收当前产物",
        execute("accept", f => ({ ...(row.acceptance.occurrence_id ? {occurrence_id: row.acceptance.occurrence_id} : row.acceptance), evidence: f.get("evidence") }))));
    }
    section.append(actions);
    if (navigation.dataset.resources === "true" && row.kind !== "parent") section.append(resourcePanel({id: issue.project_id}, {
      task: item.root_task_id, child, repo: row.repo, node: row.node || "local",
    }));
  }
  return section;
}

async function drafts(panel, preferred = "", template) {
  const projects = await request("/projects");
  const path = "/me/drafts";
  panel.append(el("h2", "私有草稿"));
  if (writable && projects.length) {
    const draft = template
      ? { project_id: preferred, title: template.name, objective: template.objective, repo: template.repo, node: template.node, spec: template.spec, template_id: template.id, template_version: template.version }
      : { project_id: preferred };
    panel.append(group(template ? "从模板创建草稿" : "新建草稿", draftEdit(draft, projects)));
    if (template) panel.lastElementChild.open = true;
  }
  panel.append(styled("p", "muted", "提交前可选择哪些私有消息进入事项。"));
  const page = async (cursor = "") => {
    const result = await request(path + query({ cursor }));
    for (const draft of result.items) {
      const card = el("article", "", el("h3", draft.title || "未命名草稿"));
      if (draft.published_issue) {
        card.append(button("打开已提交事项", () => openIssue(draft.published_issue)));
      } else if (writable) {
        card.append(group("编辑草稿", draftEdit(draft, projects)),
          group("选择私聊内容并提交", form([
            ...(draft.messages || []).map(m => {
              const label = field(m.text, "selected", false, "checkbox");
              label.querySelector("input").value = m.id;
              return label;
            }),
            draft.spec && field("同时排队派发任务规范", "dispatch", false, "checkbox"),
          ], "提交共享事项", async (f, requestID) => {
            const result = await request(path + "/" + enc(draft.id) + "/publish", { method: "POST", requestID, body: {
              revision: draft.revision, selected: f.getAll("selected"), dispatch: f.has("dispatch"),
            }});
            await openIssue(result.issue.id);
          })));
      }
      panel.append(card);
    }
    if (result.has_more) more(panel, () => page(result.next_cursor));
  };
  await page();
}

function draftEdit(draft, projects) {
  const project = draft.id && projects.find(p => p.id === draft.project_id);
  const fields = [
    project ? el("p", project.name) : select("项目", "project_id", projects.map(p => [p.id, p.name]), draft.project_id),
    field("标题", "title", draft.title), field("共享目标", "objective", draft.objective, "textarea", false),
    field("私有原始请求", "source", draft.source, "textarea", false),
    field("私有消息，每行一条", "messages", draft.messages?.map(m => m.text).join("\n"), "textarea", false),
    field("仓库别名", "repo", draft.repo, "text", false), field("节点", "node", draft.node, "text", false),
    field("任务规范 JSON", "spec", draft.spec ? JSON.stringify(draft.spec, null, 2) : "", "textarea", false),
  ];
  const editor = form(fields, "保存私有草稿", async (f, requestID) => {
    const value = {
      ...draft, project_id: project?.id || f.get("project_id"), title: f.get("title"), objective: f.get("objective"), source: f.get("source"),
      repo: f.get("repo"), node: f.get("node") || undefined, spec: f.get("spec") ? JSON.parse(f.get("spec")) : undefined,
      messages: f.get("messages").split("\n").filter(Boolean).map((text, i) => ({ id: "message-" + (i + 1), text })),
    };
    await request("/me/drafts", { method: "POST", requestID, body: { draft: value } });
    await show(drafts);
  });
  editor.prepend(button("从私有请求整理消息", () => {
    const source = editor.elements.source.value.trim();
    if (!source) throw new Error("请输入私有原始请求。");
    const lines = source.split(/\r?\n/).map(line => line.trim()).filter(Boolean);
    editor.elements.messages.value = lines.join("\n");
  }));
  return editor;
}

async function downloadTaskArtifact(id) {
  const endpoint = "/tasks/" + enc(id);
  const manifest = await request(endpoint + "/artifact");
  const parts = [];
  let offset = 0;
  do {
    const chunk = await request(endpoint + "/artifacts/" + enc(manifest.ID) + query({offset}));
    parts.push(Uint8Array.from(atob(chunk.Data || ""), c => c.charCodeAt(0)));
    offset = chunk.NextOffset;
  } while (offset != null);
  const url = URL.createObjectURL(new Blob(parts, {type: "text/x-diff"}));
  const download = link("下载任务产物", url);
  download.download = id + ".patch";
  download.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function tasks(panel) {
  const output = el("div");
  const page = async (cursor = "") => {
    const data = await request("/tasks" + query({cursor, limit: 50}));
    if (!cursor) output.replaceChildren();
    for (const row of data.tasks) {
      const card = el("article", "", link(row.task_id, taskWebPath(row.task_id)), el("p", [row.status, row.reason, row.repo].filter(Boolean).join(" · ")));
      if (!row.repo && ["completed", "blocked", "stopped", "awaiting_acceptance"].includes(row.status)) {
        card.append(button("下载报告产物", () => downloadTaskArtifact(row.task_id)));
      }
      output.append(card);
    }
    if (data.has_more) more(output, () => page(data.next_cursor));
    if (!output.children.length) output.append(el("p", "暂无任务。"));
  };
  panel.append(el("h2", "任务"));
  if (navigation.dataset.submit === "true") {
    panel.append(group("提交普通任务", form([
      field("目标", "objective", "", "textarea"),
      field("输入材料", "material", "", "textarea", false),
      field("验收条件", "acceptance", "", "textarea"),
    ], "提交", async (f, requestID) => {
      const material = String(f.get("material")).trim();
      const spec = {
        schema_version: 1,
        worker_contract: {
          objective: f.get("objective"),
          scope: "Work in the isolated task workspace. Write the report and supporting files here.",
          authorization: "Read the submitted materials and write task output in this workspace.",
          acceptance: [{id: "report", kind: "manual", description: f.get("acceptance")}],
        },
        materials: material ? [material] : [],
      };
      const receipt = await request("/tasks", {method: "POST", requestID, body: {spec}});
      location.assign(taskWebPath(receipt.task_id));
    })));
  }
  panel.append(output);
  await page();
}

function openIssue(id, showRepair = false) {
  const url = workbenchPath + "?issue=" + enc(id) + (showRepair ? "&repair=1" : "");
  if (location.pathname + location.search !== url) history.pushState(null, "", url);
  return show(issueDetail, id, showRepair);
}
function openProject(project) {
  const url = workbenchPath + "?project=" + enc(project.id);
  if (location.pathname + location.search !== url) history.pushState(null, "", url);
  return show(projectDetail, project);
}

async function locationScreen() {
  const parameters = new URLSearchParams(location.search);
  const task = parameters.get("task");
  if (navigation.dataset.localTasks === "true" && /^task-[0-9a-f]{32}$/.test(task || "")) {
    return show(panel => Promise.resolve(panel.append(
      el("h2", "任务产物"), link(task, taskWebPath(task)), button("下载报告产物", () => downloadTaskArtifact(task)))));
  }
  const issue = parameters.get("issue");
  if (issue) return show(issueDetail, issue, parameters.get("repair") === "1");
  const project = parameters.get("project");
  if (project) {
    const available = await request("/projects");
    const selected = available.find(item => item.id === project);
    if (selected) return show(projectDetail, selected);
  }
  return show(navigation.dataset.projects === "true" ? inbox : tasks);
}
const screens = { inbox, projects, drafts, tasks };
navigation.addEventListener("click", event => {
  const page = screens[event.target.dataset.screen];
  if (page) run(() => {
    if (location.search) history.pushState(null, "", workbenchPath);
    return show(page);
  });
});
window.addEventListener("popstate", () => run(locationScreen));
run(locationScreen);
