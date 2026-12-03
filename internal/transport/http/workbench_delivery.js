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
  const kinds = [["agent", "Agent"], ["skill", "Skill"], ["squad", "团队"]];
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
    field("仓库别名", "repo", repo, "text", Boolean(source) || navigation.dataset.localTasks !== "true"), field("执行节点", "node", "", "text", false),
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
      revision: issue.revision, repo: f.get("repo") || undefined, node: f.get("node") || undefined,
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
  const details = group("历史自动化投递");
  const output = el("div");
  const page = async (cursor = "") => {
    const data = await optional(path + query({cursor}), null);
    if (!data) {
      output.replaceChildren(el("p", "查看历史规则需要项目管理员权限。"));
      return;
    }
    if (!cursor) output.replaceChildren();
    for (const rule of data.items) {
      const item = path + "/" + enc(rule.id);
      const receipts = el("div");
      const card = el("article", "", el("h3", rule.id), el("p", [rule.action, rule.source, rule.state, "v" + rule.version, rule.publisher, rule.executor].join(" · ")));
      const read = async () => {
        const rows = await request(item + "/deliveries");
        receipts.replaceChildren(...((rows || []).map(row => {
          const entry = el("div", "", el("p", [row.id, row.state, row.reason, row.merged_into, row.root_task_id].filter(Boolean).join(" · ")),
            row.issue_id ? button("查看事项", () => openIssue(row.issue_id)) : null);
          if (writable && ["pending", "in_flight", "unknown"].includes(row.state)) {
            entry.append(form([], "核对旧投递", async (_, requestID) => {
              await request(item + "/deliveries/" + enc(row.id) + "/reconcile", {method: "POST", requestID});
              await read();
            }));
          }
          return entry;
        })));
        if (!rows?.length) receipts.append(el("p", "暂无投递。"));
      };
      card.append(button("查询投递回执", read), receipts);
      output.append(card);
    }
    if (data.has_more) more(output, () => page(data.next_cursor));
  };
  details.append(output);
  return onOpen(details, page);
}

function gitPanel(issue) {
  const path = issuePath(issue.id) + "/vcs";
  const details = group("历史 Git 交付");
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
      if (row.external?.url && /^https?:\/\//.test(row.external.url)) card.append(link("打开外部产物", row.external.url));
      if (row.external?.error) card.append(el("p", row.external.error));
      if (writable && ["pending", "in_flight", "unknown"].includes(row.state)) {
        card.append(button("读取核对标记", async () => {
          const retained = await request("/vcs/" + enc(row.id));
          card.append(el("p", retained.correlation || retained.state));
        }));
        card.append(form([field("外部结果链接", "url", "", "url", false),
          field("外部错误", "error", "", "textarea", false)], "登记结算", async (f, requestID) => {
          await request("/vcs/" + enc(row.id) + "/settle", {method: "POST", requestID,
            body: {url: f.get("url") || undefined, error: f.get("error") || undefined}});
          await load();
        }));
      }
      output.append(card);
    }
    if (!rows?.length) output.append(el("p", "暂无可见 Git 回执。"));
  };
  details.append(output);
  return onOpen(details, load);
}

function resourcePanel(project, target) {
  const path = projectPath(project.id) + "/resources";
  const details = group(target ? "历史预览清理" : "项目资源与快照");
  const output = el("div");
  const page = async (cursor = "") => {
    const resources = await request(path + query({cursor}));
    if (!cursor) output.replaceChildren();
    for (const resource of resources.items || []) {
      const item = path + "/" + enc(resource.id);
      const card = el("article", "", el("h3", resource.preview || resource.id),
        el("p", [resource.repository, resource.base_commit, resource.sha256, resource.revoked && "已撤销"].filter(Boolean).join(" · ")),
        group("快照清单", ...((resource.files || []).map(f => el("p", [f.path, f.deleted ? "删除" : f.sha256].join(" · "))))));
      if (target && resource.preview && resource.repository === target.repo && resource.nodes?.includes(target.node)) {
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
    const editor = form([repo, node, field("所选路径，每行一项", "paths", "", "textarea", false)], "捕获", async (f, requestID) => {
      if (!f.get("node")) throw new Error("请选择可用节点。");
      await request(path, {method: "POST", requestID, body: {
        repo: f.get("repo"), paths: lines(f.get("paths")), nodes: [f.get("node")],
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
    for (const [action, label] of [["stop", "停止"], ["cleanup", "清理"]]) {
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

function acceptanceSources(sources) {
  const labels = {task_contract: "初始任务合同", input_revision: "用户材料修订", worker_suggestion: "Worker 建议", unknown: "来源未知"};
  const states = {verified: "已核实", forbidden: "无查看权限", unavailable: "暂不可用", suggested: "建议",
    superseded: "已替代", withdrawn: "已撤回", stale_spec: "合同版本已变化", invalid_binding: "来源归属无效"};
  return sources?.length ? el("ul", "", ...sources.map(source => el("li", [
    labels[source.kind], states[source.state], source.task_id,
    source.spec_sha256, source.input_id, source.revision && "修订 " + source.revision,
    source.run_id, source.event_id && "事件 " + source.event_id,
    source.covered_by_check === true && "本次检查已覆盖该修订",
  ].filter(Boolean).join(" · ")))) : null;
}

function parentTaskOverview(issue, item, view) {
  const summary = view.summary;
  if (!summary) {
    const criteria = view.task?.criterion_evidence;
    return criteria?.length ? group("验收详情", ...criteria.map(row => el("section", "",
      el("h4", row.criterion_id + " · " + row.description), el("p", row.state), acceptanceSources(row.provenance)))) : null;
  }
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
      acceptanceSources(row.provenance),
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

function attemptReviewPanel(issue, item, row, child, canPropose) {
  const path = taskPath(issue.id, item.root_task_id);
  const workflow = issuePath(issue.id) + "/workflow";
  const recovery = workflow + "/line-review/" + enc(row.task_id);
  const choices = el("div");
  const selected = el("div");
  const pending = el("div");
  const details = group("按运行和尝试审阅", pending, choices, selected);
  const refreshPending = () => pending.replaceChildren(...[recoveryPanel(recovery, "重放行评提交", async receipt => {
    await openIssue(issue.id, true);
    statusLine.textContent = "已核对退修提案 " + receipt.repair.request_id;
  })].filter(Boolean));
  const page = async (cursor = "") => {
    const result = await request(path + query({child_task_id: child, operation: "evidence", section: "attempts", cursor}));
    for (const attempt of result.items || []) {
      choices.append(button(attempt.run_id + " · 尝试 " + attempt.attempt, () => load(attempt)));
    }
    if (!cursor && !result.items?.length) choices.append(el("p", "暂无已派发的 worker 尝试。"));
    if (result.next_cursor) more(choices, () => page(result.next_cursor));
  };
  let loadNumber = 0;
  const load = async attempt => {
    const current = ++loadNumber;
    const data = await request(path + query({child_task_id: child, operation: "diff", run_id: attempt.run_id, attempt: attempt.attempt}));
    if (current !== loadNumber) return;
    const diff = data.attempt_diff;
    if (!diff) throw new Error("缺少尝试差异。");
    selected.replaceChildren(el("h4", diff.run_id + " · 尝试 " + diff.attempt));
    if (diff.generation != null) selected.append(el("p", "代次 " + diff.generation));
    if (diff.gap) {
      const gaps = {
        snapshot_unobserved: "该尝试缺少快照记录", snapshot_pending: "等待尝试快照", attempt_interrupted: "尝试中断，缺少结束快照",
        before_snapshot_unavailable: "缺少启动前快照", after_snapshot_unavailable: "缺少结束快照",
        content_limit: "差异内容超出采集上限", collection_failed: "快照采集失败",
        binding_changed: "采集期间工作树绑定变化", worker_cleanup_unverified: "工作进程清理状态未知",
        artifact_unavailable: "差异产物不可用", artifact_unverified: "差异产物校验失败",
      };
      selected.append(el("p", gaps[diff.gap] || diff.gap));
      return;
    }
    selected.append(el("p", diff.before.tree + " → " + diff.after.tree));
    if (!diff.files?.length) selected.append(el("p", "两次快照之间没有文件变化。"));
    const writableAttempt = canPropose && diff.current_product_id && diff.current_product_run_id &&
      (child ? ["passed", "completed", "awaiting_acceptance", "blocked", "integration_conflict", "invalidated"].includes(row.status) : row.status === "blocked");
    let addComment;
    if (writableAttempt) {
      const comments = new Map();
      const editors = el("div");
      const reason = field("退修说明", "reason", "", "textarea");
      reason.querySelector("textarea").maxLength = 4096;
      const submit = form([editors, reason], "批量提交退修提案", async (f, requestID) => {
        const batch = [...comments.values()].map(({anchor, input}) => ({...anchor, text: input.value.trim()})).filter(note => note.text);
        if (!batch.length) throw new Error("请填写至少一条行评。");
        const target = {task_id: item.root_task_id, child_task_id: child || undefined};
        const facts = await request(workflow + "/evidence", {method: "POST", body: {target}});
        if (facts.stopped || facts.product_id !== diff.current_product_id || facts.run_id !== diff.current_product_run_id ||
            (facts.generation ?? 0) !== (diff.generation ?? 0)) {
          throw new Error("产物或成员代次已变化，请刷新后核对。");
        }
        try {
          const receipt = await request(workflow, {method: "POST", requestID, recovery, body: {
            action: "propose_repair", expected_revision: issue.revision, reason: f.get("reason"), repair: {
              target, expected_graph_revision: facts.graph_revision, expected_epoch: facts.epoch, generation: facts.generation,
              run_id: diff.current_product_run_id, product_id: diff.current_product_id,
              review: {run_id: diff.run_id, attempt: diff.attempt, artifact_sha256: diff.artifact_sha256, comments: batch},
            },
          }});
          await openIssue(issue.id, true);
          statusLine.textContent = "已提交退修提案 " + receipt.repair.request_id;
        } finally {
          refreshPending();
        }
      });
      addComment = (anchor, source) => {
        const id = JSON.stringify(anchor);
        const prior = comments.get(id);
        if (prior) {
          prior.input.focus();
          return;
        }
        if (comments.size >= 24) throw new Error("一次最多提交 24 条行评。");
        const label = anchor.path + " · " + (anchor.side === "before" ? "原 " : "新 ") + anchor.line;
        const editor = field(label, "comment", "", "textarea", false);
        const input = editor.querySelector("textarea");
        input.maxLength = 1500;
        const entry = el("div", "", el("pre", source), editor, button("移除", () => {
          comments.delete(id);
          entry.remove();
        }));
        comments.set(id, {anchor, input});
        editors.append(entry);
        input.focus();
      };
      selected.append(submit);
    }
    for (const file of diff.files || []) {
      const rows = el("div");
      const fileDetails = group(file.status + " · " + file.path, rows);
      selected.append(onOpen(fileDetails, () => renderAttemptPatch(rows, file, addComment)));
    }
  };
  refreshPending();
  return onOpen(details, page);
}

function renderAttemptPatch(container, file, addComment) {
  if (file.line_gap) {
    const gaps = {binary: "二进制文件", symlink: "符号链接", submodule: "子模块", non_utf8: "补丁包含非 UTF-8 内容"};
    container.append(el("p", gaps[file.line_gap] || file.line_gap));
    if (file.patch) container.append(el("pre", file.patch));
    return;
  }
  const rows = file.patch?.split("\n") || [];
  let before = 0;
  let after = 0;
  let beforeLeft = 0;
  let afterLeft = 0;
  let valid = true;
  let offset = 0;
  const next = () => {
    const end = Math.min(rows.length, offset + 200);
    for (; offset < end; offset++) {
      const row = rows[offset];
      const hunk = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/.exec(row);
      if (row.startsWith("@@ ")) {
        if (!hunk || beforeLeft || afterLeft) valid = false;
      }
      if (hunk && valid) {
        before = Number(hunk[1]);
        beforeLeft = Number(hunk[2] ?? 1);
        after = Number(hunk[3]);
        afterLeft = Number(hunk[4] ?? 1);
        valid = [before, beforeLeft, after, afterLeft].every(Number.isSafeInteger) &&
          (!beforeLeft || before > 0) && (!afterLeft || after > 0);
      }
      const code = el("code", row);
      const deleted = valid && beforeLeft > 0 && row.startsWith("-");
      const added = valid && afterLeft > 0 && row.startsWith("+");
      if (deleted || added) {
        const line = deleted ? before++ : after++;
        if (deleted) beforeLeft--;
        else afterLeft--;
        const label = (deleted ? "原 " : "新 ") + line;
        const marker = addComment
          ? button(label + " ＋", () => addComment({path: file.path, side: deleted ? "before" : "after", line}, row))
          : styled("span", "muted", label);
        container.append(styled("div", "patch-row", "", marker, code));
      } else {
        if (valid && !hunk && (beforeLeft || afterLeft) && row !== "\\ No newline at end of file") {
          if (beforeLeft && afterLeft && (row === "" || row.startsWith(" "))) {
            before++;
            after++;
            beforeLeft--;
            afterLeft--;
          } else {
            valid = false;
          }
        }
        container.append(styled("div", "patch-row", "", code));
      }
    }
    if (offset < rows.length) more(container, next);
  };
  next();
}
