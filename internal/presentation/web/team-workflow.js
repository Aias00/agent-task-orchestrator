const prefix = '/api/v1';

function element(tag, content, attrs = {}) {
  const node = document.createElement(tag);
  if (content != null) node.textContent = content;
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  return node;
}

function formField(form, label, input) {
  const field = element('label', label);
  field.append(input);
  form.append(field);
  return input;
}

function options(select, choices) {
  for (const [value, label] of choices) select.append(element('option', label, { value }));
  return select;
}

function pathValue(value) {
  return encodeURIComponent(value);
}

function reference({ name, revision }) {
  return { name, revision };
}

class TeamPanel extends HTMLElement {
  constructor() {
    super();
    this.attachShadow({ mode: 'open' });
    this.notice = element('p', '', { role: 'status', 'aria-live': 'polite' });
    this.panel = element('section');
    this.shadowRoot.append(element('style', `
      :host{display:block;color:inherit;font:inherit;max-width:52rem}
      section{display:grid;gap:.85rem}
      h2,h3,p,ul,dl{margin:0} dt{font-weight:600} dd{margin:0 0 .4rem}
      form{display:flex;align-items:start;flex-wrap:wrap;gap:.7rem;max-width:100%}
      label{display:grid;gap:.22rem;flex:1 1 10rem;min-width:0}
      select,input,button,textarea{font:inherit;max-width:100%;padding:.38rem .5rem}
      button{cursor:pointer;align-self:end} button:disabled{cursor:default}
      details{border-block-start:1px solid color-mix(in srgb,currentColor 20%,transparent);padding:.5rem 0}
      summary{cursor:pointer} ol,ul{padding-inline-start:1.25rem}
      pre{white-space:pre-wrap;overflow-wrap:anywhere} [role=status]:empty{display:none}
      p,dd,li{overflow-wrap:anywhere}
    `), this.notice, this.panel);
  }

  async call(path, body, key) {
    const headers = new Headers();
    if (body != null) headers.set('Content-Type', 'application/json');
    if (key) headers.set('Idempotency-Key', key);
    const response = await (this.request || fetch)(prefix + path, {
      method: body == null ? 'GET' : 'POST', headers,
      body: body == null ? undefined : JSON.stringify(body),
      credentials: 'same-origin',
    });
    const envelope = await response.json();
    if (!response.ok || !envelope.ok) {
      const error = new Error(envelope.error?.message || `Request failed (${response.status})`);
      error.code = envelope.error?.code;
      throw error;
    }
    return envelope.data;
  }

  async run(action) {
    if (this.busy) return;
    this.busy = true;
    this.notice.textContent = '';
    const buttons = [...this.panel.querySelectorAll('button')].filter(button => !button.disabled);
    for (const button of buttons) button.disabled = true;
    try {
      await action();
    } catch (error) {
      this.notice.textContent = [error.code, error.message].filter(Boolean).join(' · ');
    } finally {
      this.busy = false;
      for (const button of buttons) button.disabled = false;
    }
  }

  button(parent, label, action) {
    const button = element('button', label, { type: 'button' });
    button.addEventListener('click', () => this.run(action));
    parent.append(button);
    return button;
  }

  form(parent, label, submit) {
    const form = element('form');
    parent.append(form);
    const button = element('button', label, { type: 'submit' });
    form.addEventListener('submit', event => {
      event.preventDefault();
      this.run(() => submit(form));
    });
    return { form, button };
  }

  resources(project, kind, ref) {
    const query = ref ? '?' + new URLSearchParams(reference(ref)) : '';
    return this.call(`/projects/${pathValue(project)}/team/${kind}${query}`);
  }
}

const stages = {
  triage: 'Triage', development: 'Development', review: 'Technical review',
  business_confirmation: 'Business confirmation', archived: 'Archived',
};
const blocks = {
  no_available_assignee: 'No eligible assignee', assignee_unavailable: 'Returned to the team lead',
  assignee_revoked: 'The prior assignee lost project access', handoff_loop: 'Repeated handoff escalated',
  repair_pending: 'Repair awaits approval', repair_awaiting_receipt: 'Repair awaits a DAG receipt',
  repair_stale: 'Repair plan is out of date', product_changed: 'The product tied to the prior decision changed',
  task_evidence_unavailable: 'Task evidence is unavailable',
};

/** Set issue-id and optionally supply request(path, init) before connecting. */
export class AtoIssueWorkflow extends TeamPanel {
  connectedCallback() {
    this.reload();
  }

  get issuePath() {
    return `/issues/${pathValue(this.getAttribute('issue-id'))}`;
  }

  reload() {
    return this.run(() => this.load());
  }

  async load() {
    const [issue, flow] = await Promise.all([this.call(this.issuePath), this.call(this.issuePath + '/workflow')]);
    this.issue = issue;
    this.flow = flow?.template ? flow : null;
    this.panel.replaceChildren(element('h2', issue.title));
    this.button(this.panel, 'Refresh', () => this.load());
    if (!this.flow) {
      const templates = await this.resources(issue.project_id, 'workflow');
      if (!templates.length) {
        this.panel.append(element('p', 'No project workflow templates are available.'));
        return;
      }
      const { form, button } = this.form(this.panel, 'Adopt workflow', () =>
        this.send('adopt', { template: reference(templates[Number(select.value)]) }));
      const select = formField(form, 'Template', options(element('select'), templates.map((t, i) => [i, `${t.name} · revision ${t.revision}`])));
      form.append(button);
      return;
    }

    const [template] = await this.resources(issue.project_id, 'workflow', this.flow.template);
    const [squad] = await this.resources(issue.project_id, 'squad', template.body.squad);
    this.stage = template.body.stages.find(s => s.stage === this.flow.stage);
    const facts = element('dl');
    facts.append(element('dt', 'Stage'), element('dd', stages[this.flow.stage] || this.flow.stage),
      element('dt', 'Assignee'), element('dd', this.flow.assignee || 'Unassigned'),
      element('dt', 'Workflow revision'), element('dd', `${template.name} · ${template.revision}`));
    if (this.flow.blocked) facts.append(element('dt', 'Status'), element('dd', blocks[this.flow.blocked] || this.flow.blocked));
    this.panel.append(facts);
    if (this.flow.stage !== 'archived') this.handoff(squad.body);
    const repair = this.flow.repair;
    if (repair) this.repairDetails(repair);
    if (repair && !repair.cancelled && !repair.receipt && !repair.resume || this.flow.stage === 'archived' && !this.stage?.return_to) return;

    if (this.stage?.gate === 'handoff' && this.flow.stage !== 'archived') {
      const { form, button } = this.form(this.panel, 'Complete stage', () => this.send('advance', { reason: reason.value }));
      const reason = formField(form, 'Handoff note', element('input', null, { required: '', maxlength: 4096 }));
      form.append(button);
    }
    if (this.stage?.gate !== 'handoff' || this.stage?.return_to) await this.evidenceForm();
  }

  async send(action, fields, replay) {
    const body = { action, expected_revision: this.issue.revision, ...fields };
    const fingerprint = JSON.stringify(body);
    const key = replay || (this.pending?.fingerprint === fingerprint ? this.pending.key : crypto.randomUUID());
    this.pending = { fingerprint, key };
    await this.call(this.issuePath + '/workflow', body, key);
    this.pending = null;
    await this.load();
  }

  handoff(squad) {
    const choices = [['', `Team lead (${squad.leader})`], ...squad.members.filter(id => id !== squad.leader).map(id => [id, id])];
    const { form, button } = this.form(this.panel, 'Hand off', () => this.send('handoff', { to: to.value, reason: reason.value }));
    const to = formField(form, 'Recipient', options(element('select'), choices));
    const reason = formField(form, 'Reason', element('input', null, { required: '', maxlength: 4096 }));
    form.append(button);
  }

  repairDetails(repair) {
    const box = element('details', null, { open: '' });
    box.append(element('summary', 'Repair proposal'), element('p', repair.request.reason));
    const receipt = repair.receipt || repair.preview;
    const items = element('ul');
    const facts = repair.standalone
      ? [repair.request.product_id, repair.request.run_id,
        repair.stored_input_revision && `Input revision ${repair.stored_input_revision}`,
        repair.resume?.run_id, repair.resume?.command_id].filter(Boolean)
      : [`Graph revision ${receipt.graph_revision}`, `Frozen execution site ${receipt.node || 'Local'}`,
        `Rebuild ${receipt.invalidated.join(', ')}`,
        `Retained products ${receipt.retained.map(item => item.child).join(', ') || 'None'}`];
    if (repair.request.repair_child) facts.push(`Prerequisite repair ${repair.request.repair_child}`);
    if (receipt.dependencies?.length) facts.push(`Inputs ${receipt.dependencies.join(', ')}`);
    for (const blocked of receipt.blocked || []) facts.push(`${blocked.child} · ${blocked.state}`);
    if (repair.failure) facts.push(repair.failure);
    for (const fact of facts) items.append(element('li', fact));
    box.append(items);
    this.panel.append(box);
    if (repair.cancelled || repair.receipt || repair.resume) return;
    if (repair.apply_key) {
      this.button(box, 'Retry approved repair', () => this.send('apply_repair', {
        expected_revision: repair.apply_expected_revision, reason: repair.apply_reason,
      }, repair.apply_key));
      this.button(box, 'Reconcile approval', () => this.send('reconcile_repair', { reason: 'Reconcile recorded approval' }));
    } else {
      const { form, button } = this.form(box, 'Approve repair', () => this.send('apply_repair', { reason: reason.value }));
      const reason = formField(form, 'Approval note', element('input', null, { required: '', maxlength: 4096 }));
      form.append(button);
      this.button(box, 'Cancel proposal', () => this.send('cancel_repair', { reason: 'Withdraw repair proposal' }));
    }
  }

  async evidenceForm() {
    const links = (await this.call(this.issuePath + '/task-links')).filter(link => link.primary);
    if (!links.length) {
      this.panel.append(element('p', 'Link a native task to view current product evidence.'));
      return;
    }
    const title = element('h3', 'Task evidence');
    this.panel.append(title);
    const result = element('section');
    const { form, button } = this.form(this.panel, 'Read current evidence', async () => {
      const target = { task_id: root.value };
      if (child.value.trim()) target.child_task_id = child.value.trim();
      const facts = await this.call(this.issuePath + '/workflow/evidence', { target });
      result.replaceChildren(element('p', [facts.state, facts.product_id, `generation ${facts.generation}`].filter(Boolean).join(' · ')));
      this.evidenceActions(result, facts);
    });
    const root = formField(form, 'Root task', options(element('select'), links.map(link => [link.root_task_id, `${link.purpose} · ${link.root_task_id}`])));
    const child = formField(form, 'Child or final task ID', element('input', null, { pattern: 'task-[0-9a-f]{32}' }));
    form.append(button);
    this.panel.append(result);
  }

  evidenceActions(result, facts) {
    const target = facts.target;
    const matches = (facts.child_key || '') === (this.stage.member || '');
    const passes = facts.state === 'passed' || this.stage.gate === 'verified' && facts.state === 'awaiting_acceptance';
    if (!facts.stopped && matches && passes && facts.product_id && this.stage.gate !== 'handoff' && this.flow.stage !== 'archived') {
      const { form, button } = this.form(result, 'Complete stage', () => this.send('advance', {
        reason: note.value, target, product_id: facts.product_id,
      }));
      const note = formField(form, 'Decision note', element('input', null, { required: '', maxlength: 4096 }));
      form.append(button);
    }
    if (this.stage.return_to && (target.child_task_id || facts.state === "blocked" && facts.product_id) && !facts.stopped) {
      const { form, button } = this.form(result, 'Propose repair', () => this.send('propose_repair', {
        reason: reason.value,
        repair: { target, expected_graph_revision: facts.graph_revision, expected_epoch: facts.epoch,
          generation: facts.generation, run_id: facts.run_id, product_id: facts.product_id, reason: reason.value,
          criterion: criterion.value, repair_child: child?.value.trim() },
      }));
      const criterion = formField(form, 'Acceptance criterion', options(element('select'), [['', 'None selected'], ...(facts.criteria || []).map(id => [id, id])]));
      const child = target.child_task_id && formField(form, 'New prerequisite child (optional)', element('input', null, { pattern: '[a-zA-Z0-9_-]+' }));
      const reason = formField(form, 'What needs repair', element('textarea', null, { required: '', maxlength: 4096 }));
      form.append(button);
    }
  }
}

/** Set project-id and repo; the panel shows pinned Agent and Skill revisions. */
export class AtoAgentPool extends TeamPanel {
  connectedCallback() {
    this.run(() => this.load());
  }

  async load() {
    const project = this.getAttribute('project-id');
    const repo = this.getAttribute('repo');
    const agents = await this.resources(project, 'agent');
    this.panel.replaceChildren(element('h2', 'Agent pool'));
    if (!agents.length) this.panel.append(element('p', 'No Agents are available to this account.'));
    for (const agent of agents) {
      const card = element('details');
      card.append(element('summary', `${agent.name} · ${agent.body.role} · revision ${agent.revision}`),
        element('p', [agent.body.provider, agent.body.model, agent.body.protocol].filter(Boolean).join(' · ')));
      for (const ref of agent.body.skills || []) {
        const skill = element('details');
        skill.append(element('summary', `${ref.name} · revision ${ref.revision}`));
        skill.addEventListener('toggle', () => {
          if (skill.open && skill.childElementCount === 1) this.run(async () => {
            const [record] = await this.resources(project, 'skill', ref);
            skill.append(element('p', `${record.body.source} · ${record.body.source_revision}`), element('p', record.body.sha256));
          });
        });
        card.append(skill);
      }
      if (repo) {
        const preview = element('div');
        this.button(card, 'Preview capability and placement', async () => {
          const data = await this.call(`/projects/${pathValue(project)}/agent-preview`, { agent: reference(agent), repo });
          preview.replaceChildren();
          const list = element('ul');
          for (const site of data.candidates) {
            const capacity = site.node ? ` · ${site.reservations}/${site.capacity} reserved` : '';
            list.append(element('li', `${site.node || 'Local'} · ${site.reason || 'Available'}${capacity}${site.capabilities.length ? ' · ' + site.capabilities.join(', ') : ''}`));
          }
          if (list.childElementCount) preview.append(list);
          else preview.append(element('p', 'No authorized nodes match this Agent and repository.'));
          if (data.instructions) preview.append(element('h3', 'Role instructions'), element('pre', data.instructions));
        });
        card.append(preview);
      }
      this.panel.append(card);
    }
  }
}

customElements.define('ato-issue-workflow', AtoIssueWorkflow);
customElements.define('ato-agent-pool', AtoAgentPool);
