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
