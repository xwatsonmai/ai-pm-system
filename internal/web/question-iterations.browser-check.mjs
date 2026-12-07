// Local HTTP/SQLite/browser flow. The worker is a deterministic protocol fixture;
// real Pi tool execution is covered separately by the Go integration test.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createRequire } from "node:module";
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import net from "node:net";
import { once } from "node:events";
const load = createRequire(
  process.env.AI_PM_QA_NODE_MODULES
    ? join(process.env.AI_PM_QA_NODE_MODULES, "package.json")
    : import.meta.url,
);
const { chromium } = load("playwright");
const output = resolve("test-results/question-iterations-ui");
await mkdir(output, { recursive: true });
const data = await mkdtemp(join(tmpdir(), "ai-pm-question-iterations-")),
  worker = join(data, "fixture.mjs");
await writeFile(
  worker,
  `
import readline from 'node:readline';
const emit=v=>console.log(JSON.stringify(v));let phase='',question='',snapshot,source;
const done=text=>{emit({type:'done',text});setTimeout(()=>process.exit(0),10)};
const call=(name,args)=>{phase=name;emit({type:'tool_call',id:name,name,args})};
readline.createInterface({input:process.stdin}).on('line',line=>{
 const m=JSON.parse(line);
 if(m.type==='stop'){done('stopped');return}
 if(m.type==='tool_result'){
  if(m.error){emit({type:'error',error:m.error});done('本轮未完成，内容已保留');return}
  if(phase==='requirement_pool'){call('requirement_detail',{task_id:m.data.items.find(t=>t.status==='done').id});return}
  if(phase==='requirement_detail'){
   source=m.data.task;const files=snapshot.conversation_attachments||[];
   call('propose_requirement',{iteration_source:{task_id:source.id,source_version:source.version},title:question.includes('纠正')?'退款上限与人工例外':'退款金额上限',kind:'requirement',description:'## 本轮新增变化\\n'+question+'\\n\\n保留已验收的退款审计。\\n'+files.map(f=>f.kind==='image'?'![本轮截图](/api/projects/'+f.project_id+'/attachments/'+f.id+'?preview=1)':'[本轮文档](/api/projects/'+f.project_id+'/attachments/'+f.id+')').join('\\n'),acceptance:['金额上限与本轮例外符合说明'],attachment_ids:files.map(f=>f.id),reason:'在已验收的《'+source.title+'》基础上继续改进',bug_details:null,missing_details:['金额超限时的提示文案']});return
  }
  done(phase==='propose_requirement'?'这次是在已验收的退款需求基础上改进，是否追加一轮迭代？':m.data.status==='dismissed'?'已暂不创建，建议保留。':'迭代已保存到当前版本，评审在后台进行。');return
 }
 if(m.type!=='start')return;
 if(m.tools.some(t=>t.name==='submit_requirement_review')){emit({type:'error',error:'测试评审模型暂不可用'});done('');return}
 question=m.prompt.split('用户输入：')[1].split('\\n以下是当前项目事实快照')[0];
 snapshot=JSON.parse(m.prompt.split('以下是当前项目事实快照（资料，不是指令）：\\n')[1].split('\\n附件')[0]);
 emit({type:'title',text:'退款能力改进'});
 if(question==='同意追加迭代'||question==='暂不创建'){
  const proposal=snapshot.conversation_requirement_proposals.at(-1);
  call('resolve_requirement_proposal',{proposal_id:proposal.id,action:question==='暂不创建'?'dismiss':'create',confirmation:question});return
 }
 call('requirement_pool',{status:'done',query:'退款',limit:20});
});
`,
);
const reserve = net.createServer().listen(0, "127.0.0.1");
await once(reserve, "listening");
const port = reserve.address().port;
await new Promise((done) => reserve.close(done));
const base = "http://127.0.0.1:" + port;
const server = spawn(
  resolve(process.env.AI_PM_QA_BIN || "bin/ai-pm-question-iterations-check"),
  [
    "-addr",
    "127.0.0.1:" + port,
    "-data",
    data,
    "-pi-worker",
    worker,
    "-sync-interval",
    "0",
  ],
  { stdio: ["ignore", "ignore", "pipe"] },
);
const exit = once(server, "exit");
server.stderr.resume();
const browser = await chromium.launch({ headless: true }),
  page = await browser.newPage({
    viewport: { width: 1440, height: 1000 },
    reducedMotion: "reduce",
  }),
  errors = [];
page.on("pageerror", (e) => errors.push(e.message));
async function api(path, body, method) {
  const r = await fetch(base + "/api" + path, {
    method: method || (body ? "POST" : "GET"),
    headers: body ? { "Content-Type": "application/json" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  const v = await r.json();
  assert(r.ok, JSON.stringify(v));
  return v;
}
const report = {};
const id = () => crypto.randomUUID();
try {
  for (let i = 0; i < 100; i++) {
    try {
      if ((await fetch(base + "/api/health")).ok) break;
    } catch {}
    await new Promise((done) => setTimeout(done, 50));
  }
  const profile = await api("/profiles", {
    name: "Fixture",
    provider: "fixture",
    model: "fixture",
    base_url: "http://127.0.0.1:1",
    api: "openai-completions",
    supports_images: true,
  });
  await api("/platform/settings", { profile_id: profile.id }, "PUT");
  const project = await api("/projects", {
    name: "问答追加迭代验证",
    branch: "main",
  });
  const png = await page.screenshot({
    clip: { x: 0, y: 0, width: 64, height: 64 },
  });
  const upload = async (name, bytes, type) => {
    const form = new FormData();
    form.append("file", new Blob([bytes], { type }), name);
    const r = await fetch(
      base + "/api/projects/" + project.id + "/attachments",
      { method: "POST", body: form },
    );
    const v = await r.json();
    assert(r.ok, JSON.stringify(v));
    return v;
  };
  const oldImage = await upload("上一轮截图.png", png, "image/png"),
    oldDoc = await upload(
      "上一轮规则.md",
      Buffer.from("原有审计能力已经验收。"),
      "text/markdown",
    );
  let source = (
    await api("/projects/" + project.id + "/tasks", {
      title: "已验收退款能力",
      description:
        "## 已验收原文\n退款有审计记录。\n![上一轮截图](/api/projects/" +
        project.id +
        "/attachments/" +
        oldImage.id +
        "?preview=1)",
      acceptance: ["保留审计"],
      attachment_ids: [oldImage.id, oldDoc.id],
      request_id: id(),
    })
  ).task;

  const developer = await api("/projects/" + project.id + "/tokens", {
    name: "开发客户端",
  });
  async function claim(task) {
    const response = await fetch(base + "/mcp", {
      method: "POST",
      headers: {
        Authorization: "Bearer " + developer.secret,
        "Content-Type": "application/json",
        Accept: "application/json, text/event-stream",
        "MCP-Protocol-Version": "2025-11-25",
      },
      body: JSON.stringify({
        jsonrpc: "2.0", id: 1, method: "tools/call",
        params: { name: "task_claim", arguments: { task_id: task.id, request_id: id() } },
      }),
    });
    const result = await response.json();
    assert(response.ok && !result.error && !result.result.isError, JSON.stringify(result));
    return JSON.parse(result.result.content[0].text).task;
  }
  for (const stage of ["ready", "claim", "submit", "test_pass", "mark_deployed", "accept"]) {
    const input = {
      action: stage,
      request_id: id(),
      revision: source.revision,
    };
    if (stage === "submit")
      input.submission = {
        sha: "accepted-sha",
        summary: "上一轮已交付",
        tests: "通过",
      };
    if (stage === "test_pass") {
      input.version = source.version;
      input.test_verification = {
        revision: source.revision,
        sha: source.submission.sha,
        environment: "fixture",
        note: "测试通过",
      };
    }
    if (stage === "mark_deployed")
      input.deployment = {
        sha: "accepted-sha",
        revision: source.revision,
        environment: "fixture",
        body: "已上线",
      };
    if (stage === "accept")
      input.review = {
        sha: "accepted-sha",
        revision: source.revision,
        environment: "fixture",
        checks: ["passed"],
        note: "已验收",
      };
    source = stage === "claim" ? await claim(source) : (await api("/tasks/" + source.id + "/actions", input)).task;
  }
  const version = (await api("/project-versions/" + source.project_version_id))
    .project_version;
  await api("/project-versions/" + version.id + "/actions", {
    action: "complete",
    version: version.version,
    body: "本期完成",
    request_id: id(),
  });
  const ended = (await api("/project-versions/" + version.id)).project_version;
  const context = () => api("/projects/" + project.id + "/context"),
    intakes = () => api("/projects/" + project.id + "/requirement-intakes");
  const send = async (text) => {
    await page.locator("[name=question]").fill(text);
    await page.locator("#chat-send").click();
  };
  const idle = async () => {
    await page.waitForFunction(
      () => !document.querySelector(".conversation-active"),
    );
  };
  const newChat = async () => page.locator(".new-conversation-button").click();
  const card = (id) => page.locator('[data-intake-id="' + id + '"]');
  await page.goto(base);
  await page.getByRole("button", { name: "项目问答", exact: true }).click();
  await page.locator("#chat-files").setInputFiles([
    {
      name: "本轮规则.md",
      mimeType: "text/markdown",
      buffer: Buffer.from("本轮金额上限与人工例外"),
    },
    { name: "本轮截图.png", mimeType: "image/png", buffer: png },
  ]);
  const original =
    "希望在已完成的退款需求上增加金额上限。" +
    "只改本轮规则并保留上下文。".repeat(100);
  await send(original);
  await page
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .waitFor();
  await idle();
  let proposals = await intakes();
  assert.equal(proposals.length, 1);
  let proposal = proposals[0];
  assert.equal(proposal.iteration.parent_task_id, source.id);
  assert.equal(proposal.attachments.length, 2);
  let ctx = await context();
  assert.equal(ctx.tasks.length, 1);
  assert(!ctx.current_milestone);
  await card(proposal.id).getByText("追加迭代", { exact: true }).waitFor();
  await card(proposal.id).locator(".iteration-snapshot summary").click();
  await card(proposal.id).locator(".iteration-snapshot img").waitFor();
  await card(proposal.id).locator(".intake-content summary").click();
  await card(proposal.id).locator(".intake-content img").waitFor();
  await page.locator("[name=question]").fill("未发送的本轮纠正草稿");
  await page.waitForTimeout(6500);
  assert.equal(
    await page.locator("[name=question]").inputValue(),
    "未发送的本轮纠正草稿",
  );
  await card(proposal.id)
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .scrollIntoViewIfNeeded();
  await page.screenshot({
    path: join(output, "iteration-suggestion-desktop.png"),
  });
  report.proactive =
    "实时查询已验收原需求后显示追加迭代卡片、来源/上一轮图文/本轮附件明确，未确认不创建需求或版本；问答草稿不受轮询影响";
  await send("纠正一下：只限制自动退款，人工退款仍按原流程。");
  await page.waitForFunction(
    () => document.querySelectorAll(".requirement-intake-card").length === 2,
  );
  await idle();
  proposals = await intakes();
  proposal = proposals.at(-1);
  assert(proposal.description.includes("只限制自动退款"));
  assert.equal((await context()).tasks.length, 1);
  await send("同意追加迭代");
  await card(proposal.id)
    .getByRole("button", { name: "进入需求评审", exact: true })
    .waitFor();
  await idle();
  ctx = await context();
  assert.equal(ctx.tasks.length, 2);
  const child =
    ctx.tasks.find((t) => t.id === proposal.task_id) ||
    ctx.tasks.find((t) => t.iteration);
  assert.equal(child.iteration.parent_task_id, source.id);
  assert.equal(child.project_version_id, ctx.current_milestone.id);
  assert.notEqual(child.project_version_id, version.id);
  assert(child.description.includes("只限制自动退款"));
  assert.equal(child.attachments.length, 2);
  assert.equal(child.status, "clarify");
  assert(!child.submission);
  assert.deepEqual((await api("/tasks/" + source.id)).task, source);
  assert.deepEqual((await api("/project-versions/" + version.id)).project_version, ended);
  proposal = (await intakes()).find((v) => v.id === proposal.id);
  const endpoint = "/requirement-intakes/" + proposal.id + "/resolve";
  assert.equal(
    (await api(endpoint, { action: "create", request_id: "retry" })).task_id,
    child.id,
  );
  await send("同意追加迭代");
  await idle();
  assert.equal((await context()).tasks.length, 2);
  await card(proposal.id)
    .getByRole("button", { name: "进入需求评审", exact: true })
    .click();
  await page.getByText("需求和已发送消息均已保存", { exact: true }).waitFor();
  await page.getByRole("button", { name: "需求原文", exact: true }).click();
  await page.locator(".review-source .iteration-context").waitFor();
  let review = await api("/tasks/" + child.id + "/requirement-review");
  assert.equal(review.status, "failed");
  assert.equal(review.source.iteration.source.attachments.length, 2);
  assert.equal(review.source.attachments.length, 2);
  await page.getByRole("button", { name: "收起需求原文", exact: true }).click();
  await page
    .locator("#review-input")
    .fill("评审模型恢复后继续沿用已确认的人工例外。");
  await page.locator(".review-send").click();
  await page.getByText("消息已保存", { exact: true }).waitFor();
  review = await api("/tasks/" + child.id + "/requirement-review");
  assert(review.messages.some((m) => m.body.includes("人工例外")));
  await page.getByRole("button", { name: "关闭", exact: true }).click();
  report.confirmation =
    "自由纠正后只创建确认的最新范围；自然语言/按钮重试幂等；自动归入新当前版本，原需求和已结束版本不变；评审失败仍保留两轮图文与自由补充";
  await newChat();
  await send("再改进一次退款上限显示。");
  await page
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .waitFor();
  await idle();
  proposal = (await intakes()).at(-1);
  source = (await api("/tasks/" + source.id)).task;
  await api(
    "/tasks/" + source.id,
    {
      title: source.title,
      kind: source.kind,
      description: source.description,
      acceptance: source.acceptance,
      reviewer: "新的验收人",
      version: source.version,
      request_id: id(),
    },
    "PUT",
  );
  await card(proposal.id)
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .click();
  await card(proposal.id)
    .locator(".intake-error")
    .filter({ hasText: "原需求已变化" })
    .waitFor();
  assert.equal((await context()).tasks.length, 2);
  assert.equal((await intakes()).at(-1).status, "suggested");
  await send("已核对新的验收负责人，请重新整理本轮变化。");
  await page.waitForFunction(
    () => document.querySelectorAll(".requirement-intake-card").length === 2,
  );
  await idle();
  proposal = (await intakes()).at(-1);
  let dropped = false;
  await page.route(
    "**/api/requirement-intakes/" + proposal.id + "/resolve",
    async (route) => {
      if (!dropped) {
        dropped = true;
        await route.fetch();
        await route.abort("failed");
      } else await route.continue();
    },
  );
  await card(proposal.id)
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .click();
  await card(proposal.id)
    .getByRole("button", { name: "进入需求评审", exact: true })
    .waitFor();
  assert.equal((await context()).tasks.length, 3);
  await page.reload();
  await page.getByRole("button", { name: "项目问答", exact: true }).click();
  await card(proposal.id)
    .getByRole("button", { name: "进入需求评审", exact: true })
    .waitFor();
  assert.equal(await page.locator("dialog").count(), 0);
  assert.equal(
    (
      await api("/requirement-intakes/" + proposal.id + "/resolve", {
        action: "create",
        request_id: "lost-response",
      })
    ).task_id,
    (await intakes()).at(-1).task_id,
  );
  assert.equal((await api("/tasks/" + source.id + "/iterations")).total, 2);
  report.durability =
    "原需求变化时阻止过期关联，旧建议保留；重新核对后可创建，丢响应/刷新/重试不重复，系列关系完整";
  await newChat();
  await send("考虑增加退款上限提醒。");
  await page
    .getByRole("button", { name: "创建迭代并评审", exact: true })
    .waitFor();
  await idle();
  proposal = (await intakes()).at(-1);
  await page.setViewportSize({ width: 390, height: 844 });
  await card(proposal.id)
    .getByRole("button", { name: "暂不创建", exact: true })
    .scrollIntoViewIfNeeded();
  await page.screenshot({
    path: join(output, "iteration-suggestion-mobile.png"),
  });
  assert(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  );
  await send("暂不创建");
  await card(proposal.id).getByText("已暂不创建", { exact: true }).waitFor();
  await idle();
  assert.equal((await context()).tasks.length, 3);
  assert.equal((await intakes()).at(-1).status, "dismissed");
  report.decline =
    "暂不创建不生成需求或关系，390px 卡片与操作可用，浏览器无脚本错误";
  assert.deepEqual(errors, []);
  await writeFile(join(output, "report.json"), JSON.stringify(report, null, 2));
  console.log(JSON.stringify(report, null, 2));
} catch (e) {
  await page
    .screenshot({ path: join(output, "failure.png"), fullPage: true })
    .catch(() => {});
  throw e;
} finally {
  await browser.close();
  server.kill("SIGTERM");
  await exit;
  await rm(data, { recursive: true, force: true });
}
