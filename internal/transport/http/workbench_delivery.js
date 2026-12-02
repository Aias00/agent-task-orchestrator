"use strict";

const lines = value => value.split("\n").map(line => line.trim()).filter(Boolean);

function onOpen(details, load) {
  details.addEventListener("toggle", () => {
    if (details.open && !details.dataset.loaded) run(async () => {
      if (details.dataset.loaded) return;
      details.dataset.loaded = "pending";
      try {
        await load();
        details.dataset.loaded = "true";
      } catch (error) {
        delete details.dataset.loaded;
        throw error;
      }
    });
  });
  return details;
}

function issueWorkflowPanel(issue) {
  const details = group("团队交接与退修");
  return onOpen(details, async () => {
    const element = el("ato-issue-workflow");
    element.setAttribute("issue-id", issue.id);
    element.request = (path, init) => fetch(workbenchPath + path, init);
    details.append(element);
  });
}

function teamProjectPanel(project, member) {
  const path = projectPath(project.id);
  const output = el("div");
  const kinds = [["agent", "Agent"], ["skill", "Skill"], ["squad", "团队"], ["workflow", "工作流"]];
  const pool = el("div");
  const details = group("团队与 Agent", pool, output);
  const repos = project.repositories || [];
  const preview = repo => {
    const element = el("ato-agent-pool");
    element.setAttribute("project-id", project.id);
    if (repo) element.setAttribute("repo", repo);
    element.request = (path, init) => fetch(workbenchPath + path, init);
    pool.replaceChildren(element);
  };
  return onOpen(details, async () => {
    if (repos.length > 1) details.insertBefore(form([select("预览仓库", "repo", repos.map(repo => [repo, repo]))],
      "切换预览仓库", async f => preview(f.get("repo"))), pool);
    preview(repos[0]);
    const load = async (kind, name, revision) => {
      const records = await request(path + "/team/" + kind + query({name, revision}));
      output.replaceChildren();
      for (const record of records || []) {
        const card = el("article", "", el("h3", record.name + " · v" + record.revision));
        card.append(el("pre", JSON.stringify(record.body, null, 2)));
        if (writable && member) card.append(teamSaveForm(kind, record));
        output.append(card);
      }
      if (!records?.length) output.append(el("p", "没有可见版本。"));
    };
    const teamSaveForm = (kind, record) => form([
      record ? null : select("类型", "kind", kinds),
      field("名称", "name", record?.name),
      field("内容 JSON", "body", record ? JSON.stringify(record.body, null, 2) : "", "textarea"),
    ], record ? "保存新版本" : "创建团队资源", async (f, requestID) => {
      const resourceKind = kind || f.get("kind");
      const saved = await request(path + "/team/" + resourceKind, {method: "POST", requestID, body: {
        name: f.get("name"), expected_revision: record?.revision || 0, body: JSON.parse(f.get("body")),
      }});
      await load(resourceKind, saved.name);
    });
    details.append(form([select("类型", "kind", kinds), field("名称", "name", "", "text", false),
      field("版本", "revision", "", "number", false)], "查询团队资源",
    f => load(f.get("kind"), f.get("name"), f.get("revision"))));
    if (writable && member) details.append(group("新建团队资源", teamSaveForm()));
  });
}

function dispatchForm(issue, source, repo = "") {
  return form([
    field("仓库别名", "repo", repo), field("执行节点", "node", "", "text", false),
    field("用途", "purpose"), field("任务规范 JSON", "spec", "", "textarea"),
    field("本次目标", "objective", issue.objective, "textarea"),
    field("输入引用，每行一项", "inputs", "", "textarea", false),
    field("预期交付物，每行一项", "outputs", "", "textarea"),
    field("完成条件，每行一项", "acceptance", "", "textarea"),
    field("Agent 分工 JSON（可填写角色或固定版本）", "agents", "", "textarea", false),
    source ? field("新增要求", "material", "", "textarea") : field("续办来源 JSON（历史产物）", "continuation", "", "textarea", false),
    field("明确共享证据", "share", false, "checkbox"),
  ], source ? "提交续办" : "排队派发", async (f, requestID, fresh) => {
    const body = {
      revision: issue.revision, repo: f.get("repo"), node: f.get("node") || undefined,
      purpose: f.get("purpose"), spec: JSON.parse(f.get("spec")), share: f.has("share"),
    };
    if (f.has("objective")) body.plan = {objective: f.get("objective"), inputs: lines(f.get("inputs")),
      outputs: lines(f.get("outputs")), acceptance: lines(f.get("acceptance"))};
    if (f.get("agents")) body.agents = JSON.parse(f.get("agents"));
    if (source) body.continuation = {...source, material: f.get("material")};
    else if (f.get("continuation")) body.continuation = JSON.parse(f.get("continuation"));
    const path = issuePath(issue.id) + "/dispatches";
    const result = await request(path, {method: "POST", requestID, body, fresh, recovery: path});
    await showDispatchReceipt(issue, result);
  }, source ? "另建独立续办" : "另建独立派发");
}

async function showDispatchReceipt(issue, result) {
  await openIssue(issue.id);
  statusLine.textContent = ["派发回执 " + result.id, result.state, result.failure].filter(Boolean).join(" · ");
}

function dispatchReceiptPanel(issue, id) {
  const output = el("div");
  return el("div", "", button("查询派发回执", async () => {
    const receipt = await request(issuePath(issue.id) + "/dispatches/" + enc(id));
    output.replaceChildren(el("p", [receipt.state, receipt.root_task_id, receipt.failure].filter(Boolean).join(" · ")),
      receipt.plan ? el("pre", JSON.stringify(receipt.plan, null, 2)) : null,
      ...((receipt.agents || []).map(a => el("p", [a.agent.name + " v" + a.agent.revision, a.provider, a.model,
        a.node || "local", a.child || a.role, a.deliverable, a.selection_reason].filter(Boolean).join(" · ")))),
      receipt.continuation ? el("pre", JSON.stringify(receipt.continuation, null, 2)) : null);
  }), output);
}

function productHistoryPanel(issue, child, item, repo) {
  const output = el("div");
  const details = group("历史产物与验收", output);
  const path = taskPath(issue.id, item.root_task_id);
  const page = async (cursor = "") => {
    const history = await request(path + query({child_task_id: child, operation: "evidence", section: "history", cursor}));
    for (const row of history.items || []) {
      const product = row.artifact;
      const card = el("article", "", el("p", [row.state, "代次 " + row.generation, row.run_id,
        product?.product_id, product?.commit, row.input_revision != null ? "已覆盖修订 " + row.input_revision : "",
        row.acceptance && "已记录人工验收"].filter(Boolean).join(" · ")));
      if (writable && item.primary && row.state === "passed" && row.run_id && product?.commit) {
        card.append(group("从此版本续办", dispatchForm(issue, {
          target: {task_id: item.root_task_id, child_task_id: child},
          run_id: row.run_id, product_id: product.product_id, generation: row.generation,
        }, repo)));
      }
      output.append(card);
    }
    if (!cursor && !history.items?.length) output.append(el("p", "没有历史产物。"));
    if (history.next_cursor != null) more(output, () => page(history.next_cursor));
  };
  return onOpen(details, page);
}

function channelPanel(row) {
  const url = taskWebPath(row.task_id);
  const question = row.questions?.[0]?.question_id;
  const target = question ? url + "?question=" + enc(question) + "#" + enc(question) : url;
  return group("在飞书或 Telegram 继续", link("打开个人操作页", target),
    el("p", "在已配置的飞书会话查询：状态 " + (row.parent_task_id || row.task_id)),
    el("p", "在已配置的 Telegram 会话查询：/ato status " + (row.parent_task_id || row.task_id)),
    button("复制个人操作链接", async () => {
      await navigator.clipboard.writeText(new URL(target, location.origin).href);
      statusLine.textContent = "已复制操作链接。";
    }));
}

function wakeupsPanel() {
  const details = group("自动化提醒");
  return onOpen(details, async () => {
    const rows = await optional("/me/wakeups", []);
    if (!rows.length) details.append(el("p", "当前没有提醒。"));
    for (const row of rows) details.append(el("article", "",
      el("p", [row.rule, row.at, row.state, row.reason].filter(Boolean).join(" · ")),
      button("打开事项", () => openIssue(row.issue_id))));
  });
}

function triggerPanel(project) {
  const path = projectPath(project.id) + "/trigger-rules";
  const details = group("自动化规则");
  const output = el("div");
  const page = async (cursor = "") => {
    const data = await optional(path + query({cursor}), null);
    if (!data) {
      output.replaceChildren(el("p", "规则管理需要项目管理员权限。"));
      return;
    }
    if (!cursor) output.replaceChildren();
    for (const rule of data.items) {
      const item = path + "/" + enc(rule.id);
      const receipts = el("div");
      const card = el("article", "", el("h3", rule.id), el("p", [rule.action, rule.source, rule.state, "v" + rule.version, rule.publisher, rule.executor].join(" · ")));
      const read = async () => {
        const rows = await request(item + "/deliveries");
        receipts.replaceChildren(...((rows || []).map(row => el("div", "", el("p", [row.id, row.state, row.reason,
          row.merged_into, row.root_task_id].filter(Boolean).join(" · ")),
          row.issue_id ? button("查看事项", () => openIssue(row.issue_id)) : null))));
        if (!rows?.length) receipts.append(el("p", "暂无投递。"));
      };
      card.append(button("查询投递回执", read), receipts);
      if (writable && rule.state === "active" && rule.source === "manual") {
        card.append(form([], "手动触发", async (_, requestID) => {
          await request(item + "/deliveries", {method: "POST", requestID, body: {delivery: {source: "manual"}}});
          await read();
        }));
      }
      if (writable) {
        if (rule.state === "active") card.append(form([], "暂停", (_, k) => save({id: rule.id, state: "paused"}, rule.version, "", k)));
        if (rule.state !== "revoked") card.append(form([], "撤销", (_, k) => save({id: rule.id, state: "revoked"}, rule.version, "", k)));
        const editable = {...rule, state: "active"};
        delete editable.version;
        delete editable.template_sha256;
        delete editable.publisher;
        delete editable.executor;
        card.append(group("发布规则新版本", edit(editable, rule.version, rule.executor === rule.publisher ? "" : rule.executor)));
      }
      output.append(card);
    }
    if (data.has_more) more(output, () => page(data.next_cursor));
  };
  const save = async (rule, expected_version, run_as, requestID) => {
    await request(path, {method: "POST", requestID, body: {rule, expected_version, run_as: run_as || undefined}});
    await page();
  };
  const edit = (rule, version, executor = "") => form([
    field("规则 JSON", "rule", JSON.stringify(rule, null, 2), "textarea"),
    field("发起服务主体（留空为当前用户）", "run_as", executor, "text", false),
  ], "发布", (f, k) => save(JSON.parse(f.get("rule")), version, f.get("run_as"), k));
  details.append(output);
  if (writable) details.append(group("新建规则", edit({state: "active", source: "manual", action: "create"}, 0)));
  return onOpen(details, page);
}

const unfinishedVCS = receipt => ["pending", "in_flight", "unknown"].includes(receipt.state);

function gitPanel(issue, links) {
  const path = issuePath(issue.id) + "/vcs";
  const details = group("Git 交付与 CI");
  const output = el("div");
  const load = async () => {
    const rows = await request(path);
    output.replaceChildren();
    for (const row of rows || []) {
      const f = row.fact;
      const card = el("article", "", el("h3", row.subject.remote + " · " + row.subject.head),
        el("p", [row.state, row.reason, row.subject.commit].filter(Boolean).join(" · ")));
      if (f) {
        if (/^https?:\/\//.test(f.url)) card.append(link("打开 PR / MR " + f.number, f.url));
        card.append(el("p", [f.state, "CI " + f.ci_state, f.merge_commit, f.merged_at].filter(Boolean).join(" · ")),
          ...((f.ci || []).map(check => el("p", [check.name, check.state, check.conclusion].filter(Boolean).join(" · ")))));
      }
      const refresh = async suffix => {
        await request("/vcs/" + enc(row.id) + suffix, {method: "POST"});
        await load();
      };
      if (f) card.append(button("刷新外部状态", () => refresh("/refresh")));
      if (row.state === "unknown") card.append(button("对账", () => refresh("/reconcile")));
      output.append(card);
    }
    if (!rows?.length) output.append(el("p", "暂无可见 Git 回执。"));
  };
  details.append(output);
  const roots = links.filter(link => link.primary).map(link => [link.root_task_id, link.purpose + " · " + link.root_task_id]);
  const recovery = path;
  const pending = el("div");
  const refreshPending = () => pending.replaceChildren(...[recoveryPanel(recovery, "继续原创建请求", async () => {
    await load();
    refreshPending();
  }, unfinishedVCS)].filter(Boolean));
  const edit = bind => form([
    select("根任务", "root_task_id", roots),
    field("子任务 ID", "child_task_id", "", "text", false),
    field("远端配置名称", "remote"), field("Head 分支", "head"), field("完整提交 ID", "commit"), field("Base 分支", "base"),
    bind ? field("PR / MR 编号", "number", "", "number") : field("标题", "title"),
  ], bind ? "绑定" : "创建 PR / MR", async (f, requestID) => {
    const {number, title, ...subject} = Object.fromEntries(f);
    Object.assign(subject, {issue_id: issue.id, project_id: issue.project_id});
    if (!subject.child_task_id) delete subject.child_task_id;
    try {
      await request(bind ? "/vcs/bindings" : "/vcs/pull-requests", {method: "POST", requestID,
        body: bind ? {subject, number: Number(number)} : {subject, title},
        recovery: bind ? undefined : recovery, keep: bind ? undefined : unfinishedVCS});
    } finally {
      refreshPending();
    }
    await load();
  });
  if (writable && roots.length) {
    refreshPending();
    details.append(group("绑定已有 PR / MR", edit(true)), group("创建 PR / MR", edit(false), pending));
  }
  return onOpen(details, load);
}

function resourcePanel(project, target) {
  const path = projectPath(project.id) + "/resources";
  const details = group(target ? "任务环境与预览" : "项目资源与快照");
  const output = el("div");
  const page = async (cursor = "") => {
    const resources = await request(path + query({cursor}));
    if (!cursor) output.replaceChildren();
    for (const resource of resources.items || []) {
      const item = path + "/" + enc(resource.id);
      const card = el("article", "", el("h3", resource.preview || resource.id),
        el("p", [resource.repository, resource.base_commit, resource.sha256, resource.revoked && "已撤销"].filter(Boolean).join(" · ")),
        group("快照清单", ...((resource.files || []).map(f => el("p", [f.path, f.deleted ? "删除" : f.sha256].join(" · "))))));
      if (target && resource.repository === target.repo && resource.nodes?.includes(target.node)) {
        card.append(environmentPanel(item, resource, target));
      }
      if (!target && writable) card.append(form([], resource.revoked ? "重试清理" : "撤销快照", async (_, requestID) => {
        await request(item + "/revoke", {method: "POST", requestID});
        await page();
      }));
      output.append(card);
    }
    if (resources.has_more) more(output, () => page(resources.next_cursor));
  };
  details.append(output);
  if (writable && !target && project.repositories?.length) {
    const repo = select("仓库", "repo", project.repositories.map(r => [r, r]));
    const node = select("执行节点", "node", []);
    const editor = form([repo, node, field("所选路径，每行一项", "paths", "", "textarea", false),
      field("预览声明名称", "preview", "", "text", false)], "捕获", async (f, requestID) => {
      if (!f.get("node")) throw new Error("请选择可用节点。");
      await request(path, {method: "POST", requestID, body: {
        repo: f.get("repo"), paths: lines(f.get("paths")), nodes: [f.get("node")], preview: f.get("preview") || undefined,
      }});
      await page();
    });
    const loadNodes = async () => {
      const selected = editor.elements.repo.value;
      editor.elements.node.replaceChildren();
      const ids = await optional(projectPath(project.id) + "/resource-nodes" + query({repo: selected}), []);
      if (editor.elements.repo.value !== selected) return;
      for (const id of ids) editor.elements.node.add(new Option(id, id));
    };
    editor.elements.repo.addEventListener("change", () => run(loadNodes));
    details.append(onOpen(group("捕获快照", editor), loadNodes));
  }
  return onOpen(details, page);
}

function environmentPanel(path, resource, target) {
  const env = path + "/environments/" + enc(target.task);
  const args = {node: target.node, child_task_id: target.child || undefined};
  const result = el("div");
  const showState = r => result.replaceChildren(el("p", [r.state, r.node, r.failure, r.expires_at].filter(Boolean).join(" · ")));
  const panel = el("div", "", button("读取环境状态", async () => showState(await request(env + query(args)))), result);
  if (writable) {
    const pending = el("div");
    const recovery = env + query(args);
    const refreshPending = () => pending.replaceChildren(...[recoveryPanel(recovery, "继续原预览操作", async r => {
      showState(r);
      refreshPending();
    })].filter(Boolean));
    for (const [action, label] of [["prepare", "准备"], ["start", "启动"], ["stop", "停止"], ["cleanup", "清理"]]) {
      if (resource.revoked && (action === "prepare" || action === "start")) continue;
      panel.append(form([], label, async (_, requestID) => {
        try {
          showState(await request(env, {method: "POST", requestID, body: {...args, action}, recovery}));
        } finally {
          refreshPending();
        }
      }));
    }
    refreshPending();
    panel.append(pending);
  }
  if (resource.preview && !resource.revoked) panel.append(form([field("预览文件", "path", "index.html")], "读取预览内容", async f => {
    const data = await request(env + "/content" + query({...args, path: f.get("path")}));
    const bytes = Uint8Array.from(atob(data.data || ""), c => c.charCodeAt(0));
    result.replaceChildren(el("p", data.content_type), el("pre", new TextDecoder().decode(bytes)));
  }));
  return panel;
}

const parentAttentionLabels = {
  parent_state: "父任务状态", final_acceptance: "最终验收", blocked: "交付受阻", waiting_human: "等待人工处理",
  waiting_dependencies: "依赖证据待核对", unknown: "执行状态待对账", accepted_product: "已验收产物",
  activity: "最近运行采样", worktree_changed: "宿主观测到工作树变化", checkpoint: "当前检查点",
};

function parentActionText(action) {
  const labels = {question: "待回答问题", manual_acceptance: "待验收", reconciliation: "待对账"};
  const freshness = {last_known: "最后已知", unknown: "状态待核实"};
  return [labels[action.item_type], freshness[action.freshness], action.observed_at].filter(Boolean).join(" · ");
}

function parentEvidenceButton(issue, item, ref, label, version) {
  if (!ref) return null;
  const out = el("div");
  return onOpen(group(label, out), async () => {
    const child = ref.task_id === item.root_task_id ? "" : ref.task_id;
    const data = await request(taskPath(issue.id, item.root_task_id) + query({child_task_id: child, operation: "evidence", section: ref.section}));
    if (ref.section === "version_diff") {
      if (version && (data.run_id !== version.run_id || data.generation !== version.generation || data.after_tree !== version.input_tree)) {
        out.replaceChildren(el("p", "产物版本已变化，请刷新事项。"));
        return;
      }
      const files = data.changes?.files || [];
      out.replaceChildren(el("p", data.before_tree + " → " + data.after_tree),
        files.length ? el("ul", "", ...files.map(file => el("li", file.status + " · " + file.path))) : el("p", "两版输入树无文件差异。"),
        data.changes?.truncated ? el("p", "文件列表已截断。") : null);
      return;
    }
    out.replaceChildren(el("pre", JSON.stringify(data, null, 2)));
  });
}

function parentTaskOverview(issue, item, view) {
  const summary = view.summary;
  if (!summary) return null;
  const focus = (id, label) => button(label, () => {
    const row = document.getElementById("workbench-member-" + id);
    row?.scrollIntoView({block: "start"});
    row?.focus({preventScroll: true});
  });
  const attention = current => el("div", "",
    el("p", [parentAttentionLabels[current.kind], current.member?.child_key, current.status,
      current.reason, current.responsible, current.at].filter(Boolean).join(" · ")),
    current.last_known ? el("p", ["最后核实状态", current.last_known.status, current.last_known_at].filter(Boolean).join(" · ")) : null,
    current.affected?.length ? el("p", "影响 " + current.affected.map(m => m.child_key || m.task_id).join("、")) : null,
    current.member ? focus(current.member.task_id, "成员详情") : null,
    parentEvidenceButton(issue, item, current.evidence, "查看证据"));
  const body = el("section", "", el("h4", "交付进展"), attention(summary.primary));
  if (summary.recent_progress) body.append(attention(summary.recent_progress));
  if (summary.other?.length) body.append(group("其他交付事项", ...summary.other.map(attention)));
  const children = (view.members || []).filter(row => row.kind === "child");
  const passed = children.filter(row => ["passed", "completed"].includes(row.status)).length;
  const running = children.filter(row => row.status === "running").length;
  body.append(el("p", passed + "/" + children.length + " 子任务通过 · " + running + " 项运行"));
  const activity = summary.activity;
  if (activity) body.append(el("p", [
    activity.members + " 个成员有活动采样", activity.at,
    activity.full_race ? activity.full_race + " 轮可归属的全量 race" : "",
    activity.suspected_duplicate ? "同一成员内疑似重复执行" : "",
  ].filter(Boolean).join(" · ")));

  if (activity?.samples?.length) body.append(group("成员活动采样", ...activity.samples.map(sample =>
    el("p", [sample.child_key, sample.at, sample.full_race ? sample.full_race + " 轮全量 race" : ""].filter(Boolean).join(" · "),
      focus(sample.task_id, "成员详情")))));

  const actions = view.personal_actions;
  if (actions) {
    body.append(el("h4", "当前待办"));
    for (const action of actions.items) {
      const actionLabel = ["answer", "accept"].includes(action.operation) ? "处理" : "查看";
      const detail = action.item_type === "question" && action.path
        ? link(actionLabel, basePath + action.path)
        : focus(action.task_id, actionLabel);
      body.append(el("p", parentActionText(action) + " ", detail));
    }
    if (actions.state !== "current") body.append(el("p", "待办来源不完整，显示已核实或最后已知的记录。"));
    if (actions.has_more) body.append(el("p", "还有待办，请从任务待办入口继续查看。"));
    else if (actions.state === "current" && !actions.items.length) body.append(el("p", "当前没有可见待办。"));
    if (actions.missing_sources?.length) body.append(group("缺失来源", ...actions.missing_sources.map(gap =>
      el("p", [gap.source, gap.code, gap.observed_at].filter(Boolean).join(" · "), focus(gap.task_id, "成员详情")))));
  }
  if (view.acceptance_detail) body.append(parentAcceptancePanel(issue, item, view, focus));
  return body;
}

function parentAcceptancePanel(issue, item, view, focus) {
  const detail = view.acceptance_detail;
  const states = {pending: "待验", child_evidence_final_pending: "子项已有证据，最终待验", passed: "通过",
    failed: "未通过", blocked: "审查受阻", approve: "审查通过", reject: "审查拒绝", request_changes: "审查要求修改"};
  const renderVersion = v => el("p", [v.state, v.reason, "代次 " + v.generation, v.run_id, v.product_id,
    v.commit && "提交 " + v.commit, v.base_commit && "集成基线 " + v.base_commit,
    v.input_tree && "集成树 " + v.input_tree, v.tree && "产物树 " + v.tree].filter(Boolean).join(" · "));
  const contents = el("div", "", renderVersion(detail.version));
  if (detail.previous) {
    const labels = {commit: "提交", tree: "产物树", integration_base: "集成基线", product: "产物", run: "运行"};
    contents.append(el("h4", "上一版"), renderVersion(detail.previous));
    if (detail.changes?.length) contents.append(el("p", "已核实的版本变化 · " + detail.changes.map(change => labels[change]).join("、")));
    contents.append(detail.difference
      ? parentEvidenceButton(issue, item, detail.difference, "比较两版最终验收输入", detail.version)
      : el("p", "缺少可比较的最终验收输入树。"));
  }
  for (const requirement of detail.requirements) {
    const proof = (row, label) => el("div", "",
      el("p", [label, row.criterion, states[row.state], row.source,
        row.event_id && "事件 " + row.event_id, row.reason === "evidence_unavailable" && "证据暂缺"].filter(Boolean).join(" · ")),
      row !== requirement.final && row.version ? renderVersion(row.version) : null,
      parentEvidenceButton(issue, item, row.evidence, "查看运行证据"));
    contents.append(el("section", "", el("h4", requirement.id + " · " + requirement.description),
      el("p", states[requirement.state] || requirement.state), proof(requirement.final, requirement.kind === "command" ? "最终宿主检查" : "最终人工验收"),
      ...(requirement.children || []).map(row => proof(row, row.child_key))));
  }
  const final = (view.members || []).find(row => row.task_id === detail.final.task_id);
  if (detail.review) contents.append(el("p", [states[detail.review.state], detail.review.at].filter(Boolean).join(" · ")),
    parentEvidenceButton(issue, item, {task_id: detail.final.task_id, section: "reviews"}, "查看审查"));
  else if (detail.review_configured) contents.append(el("p", "本版审查证据待核实。"));
  const decisions = view.personal_actions?.items.filter(action => action.task_id === detail.final.task_id) || [];
  if (decisions.length) contents.append(el("h4", "最终验收待办"));
  for (const decision of decisions) {
    if (decision.operation === "accept" && final?.acceptance?.occurrence_id === decision.occurrence_id && item.primary) {
      contents.append(el("p", parentActionText(decision) + " ", focus(final.task_id, "打开验收操作")));
    } else {
      contents.append(el("p", parentActionText(decision) + " ", focus(decision.task_id, "成员详情")));
    }
  }
  if (detail.history && final) contents.append(productHistoryPanel(issue, final.task_id, item, final.repo));
  return group("本版产物验收详情", contents);
}
