// Grok Build gateway for DroidProxy.
//
// Serves the OpenAI Responses and Chat Completions APIs on loopback and runs
// each conversation through the official Grok Build SDK (@cursor/sdk). The
// SDK's built-in tools stay off. The client's tools are offered to the model,
// and every call is handed back to the client, which runs it and returns the
// result in its next request.
//
// The same file ships in droidproxy and droidproxy-omarchy; keep them equal.
//
// Usage: node grok-build-gateway.mjs --dir <state dir>
//   DROIDPROXY_GATEWAY_TOKEN  bearer token every request must carry
//   DROIDPROXY_PARENT_PID     the gateway exits when this process is gone
// The gateway writes <dir>/gateway.json ({port, pid}) once it listens.

import { spawn } from "node:child_process";
import { createHash, randomBytes, timingSafeEqual } from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { brotliDecompressSync } from "node:zlib";

const SDK_PACKAGE = "@cursor/sdk";
const SDK_VERSION = "1.7.0";

const MAX_BODY_BYTES = 64 * 1024 * 1024;
const MAX_SESSIONS = 12;
const IDLE_TTL_MS = 30 * 60 * 1000;
const PARKED_TTL_MS = 60 * 60 * 1000;
const CATALOG_TTL_MS = 10 * 60 * 1000;
const LOGIN_TIMEOUT_MS = 15 * 60 * 1000;
const KEEPALIVE_MS = 10 * 1000;
const BATCH_SETTLE_MS = Number(process.env.DROIDPROXY_BATCH_SETTLE_MS || 400);
const BATCH_MAX_MS = 8000;
const MAX_REPAIRS = 3;

// ---------------------------------------------------------------------------
// Files and logging

function argValue(name) {
  const i = process.argv.indexOf(name);
  return i >= 0 ? process.argv[i + 1] : undefined;
}

const stateDir = path.resolve(argValue("--dir") || ".");
const token = process.env.DROIDPROXY_GATEWAY_TOKEN || "";
const parentPid = Number(process.env.DROIDPROXY_PARENT_PID || 0);
delete process.env.DROIDPROXY_GATEWAY_TOKEN;
delete process.env.CURSOR_API_KEY;

const authFile = path.join(stateDir, "auth.json");
const infoFile = path.join(stateDir, "gateway.json");
const logFile = path.join(stateDir, "gateway.log");
const workDir = path.join(stateDir, "workspace");
const storeDir = path.join(stateDir, "sessions");

function log(message) {
  try {
    fs.appendFileSync(logFile, `${new Date().toISOString()} ${message}\n`, { mode: 0o600 });
  } catch {}
}

function writePrivate(file, value) {
  const tmp = `${file}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, JSON.stringify(value, null, 2) + "\n", { mode: 0o600 });
  fs.renameSync(tmp, file);
}

const id = (prefix) => `${prefix}_${randomBytes(12).toString("hex")}`;
const sha = (value) => createHash("sha256").update(value).digest("hex");
const isObject = (v) => v !== null && typeof v === "object" && !Array.isArray(v);
const str = (v) => (typeof v === "string" ? v : "");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

class GatewayError extends Error {
  constructor(status, message, code) {
    super(message);
    this.status = status;
    this.code = code || "grok_build_error";
  }
}

// ---------------------------------------------------------------------------
// SDK installation

let sdkPromise = null;

function sdkEntry(dir) {
  return path.join(dir, "node_modules", "@cursor", "sdk", "dist", "esm", "index.js");
}

function npmCommand(args) {
  const binDir = path.dirname(process.execPath);
  const candidates = [
    path.join(binDir, "node_modules", "npm", "bin", "npm-cli.js"),
    path.join(binDir, "..", "lib", "node_modules", "npm", "bin", "npm-cli.js"),
    path.join(binDir, "..", "libexec", "lib", "node_modules", "npm", "bin", "npm-cli.js"),
    path.join(binDir, "npm"),
  ];
  for (const candidate of candidates) {
    try {
      const real = fs.realpathSync(candidate);
      if (real.endsWith(".js")) return [process.execPath, [real, ...args], false];
    } catch {}
  }
  return process.platform === "win32" ? ["npm.cmd", args, true] : ["npm", args, false];
}

function runNpm(cwd) {
  const args = ["install", "--omit=dev", "--no-audit", "--no-fund", "--ignore-scripts", "--loglevel=error", `${SDK_PACKAGE}@${SDK_VERSION}`];
  const [cmd, argv, shell] = npmCommand(args);
  const env = { ...process.env, PATH: path.dirname(process.execPath) + path.delimiter + (process.env.PATH || "") };
  return new Promise((resolve, reject) => {
    let output = "";
    const child = spawn(cmd, argv, { cwd, env, shell, windowsHide: true, stdio: ["ignore", "pipe", "pipe"] });
    const collect = (d) => { output = (output + d).slice(-2000); };
    child.stdout.on("data", collect);
    child.stderr.on("data", collect);
    const timer = setTimeout(() => child.kill(), 5 * 60 * 1000);
    child.on("error", (e) => { clearTimeout(timer); reject(e); });
    child.on("close", (code) => {
      clearTimeout(timer);
      if (code === 0) resolve();
      else reject(new Error(output.trim() || `npm exited with ${code}`));
    });
  });
}

async function loadSdk() {
  let entry = process.env.DROIDPROXY_GROK_BUILD_SDK;
  if (!entry) {
    const dir = path.join(stateDir, `sdk-${SDK_VERSION}`);
    entry = sdkEntry(dir);
    if (!fs.existsSync(entry)) {
      const tmp = `${dir}.tmp-${process.pid}`;
      fs.rmSync(tmp, { recursive: true, force: true });
      fs.mkdirSync(tmp, { recursive: true, mode: 0o700 });
      fs.writeFileSync(path.join(tmp, "package.json"), JSON.stringify({ name: "droidproxy-grok-build", private: true }));
      log(`installing ${SDK_PACKAGE}@${SDK_VERSION}`);
      try {
        await runNpm(tmp);
        if (!fs.existsSync(sdkEntry(tmp))) throw new Error("the installed package is incomplete");
        fs.rmSync(dir, { recursive: true, force: true });
        fs.renameSync(tmp, dir);
      } catch (e) {
        fs.rmSync(tmp, { recursive: true, force: true });
        log(`install failed: ${e.message}`);
        throw new GatewayError(502, `DroidProxy could not download the Grok Build SDK (${SDK_PACKAGE}). Check that npm works and try again. ${String(e.message).slice(0, 300)}`, "sdk_install_failed");
      }
      for (const name of fs.readdirSync(stateDir)) {
        if (name.startsWith("sdk-") && name !== path.basename(dir)) {
          fs.rmSync(path.join(stateDir, name), { recursive: true, force: true });
        }
      }
    }
  }
  return import(pathToFileURL(entry).href);
}

function getSdk() {
  if (!sdkPromise) {
    sdkPromise = loadSdk().catch((e) => {
      sdkPromise = null;
      throw e;
    });
  }
  return sdkPromise;
}

// ---------------------------------------------------------------------------
// Sign-in

function readAuth() {
  try {
    const auth = JSON.parse(fs.readFileSync(authFile, "utf8"));
    return isObject(auth) && str(auth.apiKey) ? auth : null;
  } catch {
    return null;
  }
}

function requireAuth() {
  const auth = readAuth();
  if (!auth) throw new GatewayError(401, "Sign in with Grok Build in DroidProxy to use this model.", "signed_out");
  if (auth.expiresAtMs && auth.expiresAtMs < Date.now()) {
    throw new GatewayError(401, "Your Grok Build sign-in expired. Sign in with Grok Build again in DroidProxy.", "sign_in_expired");
  }
  return auth;
}

let login = { state: "idle" };

function loginStatus() {
  return { state: login.state, url: login.url || null, error: login.error || null, email: login.email || null };
}

async function startLogin() {
  if (login.state === "starting" || login.state === "waiting") return login.ready;
  const controller = new AbortController();
  const current = { state: "starting", controller };
  login = current;
  const timer = setTimeout(() => {
    current.timedOut = true;
    controller.abort();
  }, LOGIN_TIMEOUT_MS);
  current.ready = new Promise((resolve) => {
    (async () => {
      try {
        const sdk = await getSdk();
        const result = await sdk.Cursor.auth.login({
          openBrowser: false,
          store: null,
          apiKeyName: "DroidProxy",
          signal: controller.signal,
          onLoginUrl: (url) => {
            current.url = url;
            current.state = "waiting";
            resolve();
          },
        });
        if (login !== current) return;
        clearTimeout(timer);
        if (controller.signal.aborted) throw new Error("The Grok Build sign-in was cancelled.");
        let email = str(result.email);
        if (!email) {
          try { email = str((await sdk.Cursor.me({ apiKey: result.apiKey })).userEmail); } catch {}
        }
        if (login !== current) return;
        writePrivate(authFile, {
          version: 1,
          apiKey: result.apiKey,
          email,
          expiresAtMs: result.apiKeyExpiresAtMs || null,
          createdAtMs: Date.now(),
        });
        resetSessions();
        catalogCache = null;
        backendSession = null;
        usageCache = null;
        current.state = "done";
        current.email = email;
        log("signed in");
      } catch (e) {
        if (current.cancelled) return;
        current.state = "error";
        current.error = current.timedOut ? "The Grok Build sign-in timed out. Try again." : errorMessage(e);
        log(`sign-in failed: ${current.error}`);
      } finally {
        clearTimeout(timer);
        resolve();
      }
    })();
  });
  return current.ready;
}

function cancelLogin() {
  if (login.controller && (login.state === "starting" || login.state === "waiting")) {
    login.cancelled = true;
    login.controller.abort();
  }
  login = { state: "idle" };
}

// ---------------------------------------------------------------------------
// Account usage

// The same three calls and arithmetic the Grok Build CLI uses for `grok usage`.
// The SDK has no public API for account usage.
const backendUrl = process.env.DROIDPROXY_GROK_BUILD_BACKEND || "https://api2.cursor.sh";
let backendSession = null;
let usageCache = null;

async function backendPost(route, bearer) {
  const res = await fetch(backendUrl + route, {
    method: "POST",
    redirect: "error",
    headers: { Authorization: `Bearer ${bearer}`, "Content-Type": "application/json", "Connect-Protocol-Version": "1", "x-cursor-client-type": "sdk" },
    body: "{}",
    signal: AbortSignal.timeout(10000),
  });
  if (!res.ok) {
    await res.body?.cancel();
    const err = new GatewayError(res.status === 401 ? 401 : 502, res.status === 401 ? "Grok Build rejected the saved sign-in. Sign in with Grok Build again in DroidProxy." : `Grok Build usage returned HTTP ${res.status}`, "usage_unavailable");
    throw err;
  }
  const raw = Buffer.from(await res.arrayBuffer());
  if (!raw.length) return {};
  try {
    return JSON.parse(raw.toString("utf8"));
  } catch {
    // Some responses arrive Brotli-compressed without a Content-Encoding header.
    return JSON.parse(brotliDecompressSync(raw).toString("utf8"));
  }
}

async function backendToken(apiKey, fresh) {
  const key = sha(apiKey);
  if (!fresh && backendSession?.key === key && Date.now() - backendSession.at < 10 * 60 * 1000) return backendSession.token;
  const { accessToken } = await backendPost("/auth/exchange_user_api_key", apiKey);
  if (!str(accessToken)) throw new GatewayError(502, "Grok Build usage sign-in returned no token.", "usage_unavailable");
  backendSession = { key, token: accessToken, at: Date.now() };
  return accessToken;
}

const num = (v) => (v === undefined || v === null || v === "" || !Number.isFinite(Number(v)) ? null : Number(v));
const positive = (v) => (num(v) > 0 ? num(v) : null);

function usageWindows(usage, plan, hard) {
  const planUsage = usage.planUsage;
  if (!isObject(planUsage)) return [];
  const limit = num(planUsage.limit) || 0;
  const used = num(planUsage.totalPercentUsed) ?? (limit > 0 ? ((num(planUsage.includedSpend) || 0) / limit) * 100 : null);
  if (used === null) return [];
  const info = plan?.planInfo || {};
  const period = String(info.includedUsagePeriod ?? "");
  const weekly = period.endsWith("WEEKLY") || period === "2";
  const monthly = period.endsWith("MONTHLY") || period === "1";
  const cycleEnd = positive(usage.billingCycleEnd);
  const spend = usage.spendLimitUsage || {};
  let overage = (num(spend.individualLimit) || 0) > 0;
  if (hard && (spend.limitType !== "team" || spend.individualLimit === undefined)) {
    overage = !hard.noUsageBasedAllowed && (num(hard.hardLimit) || 0) > 0;
  } else if (!hard && spend.limitType === "team" && spend.individualLimit === undefined) {
    overage = (num(spend.pooledLimit) || 0) > 0;
  }
  return [{
    title: weekly ? "Weekly" : monthly ? "Monthly" : "Credits",
    usedPercent: Math.min(100, Math.max(0, used)),
    resetsAtMs: weekly ? positive(info.includedUsageResetsAt) ?? cycleEnd : cycleEnd ?? positive(info.billingCycleEnd),
    lengthSeconds: weekly ? 7 * 86400 : monthly ? 30 * 86400 : null,
    overageBilled: overage,
  }];
}

async function readUsage() {
  const { apiKey } = requireAuth();
  const read = async (fresh) => {
    const bearer = await backendToken(apiKey, fresh);
    const rpc = (name) => backendPost(`/aiserver.v1.DashboardService/${name}`, bearer);
    const [usage, plan, hard] = await Promise.all([rpc("GetCurrentPeriodUsage"), rpc("GetPlanInfo").catch(() => null), rpc("GetHardLimit").catch(() => null)]);
    return usageWindows(usage, plan, hard);
  };
  if (usageCache && Date.now() - usageCache.at < 60000) return usageCache.windows;
  const windows = await read(false).catch((e) => {
    if (e.status !== 401) throw e;
    return read(true);
  });
  usageCache = { at: Date.now(), windows };
  return windows;
}

// ---------------------------------------------------------------------------
// Errors

function errorMessage(e) {
  return str(e?.message) || (typeof e === "string" ? e : "") || "Unknown Grok Build error";
}

function toGatewayError(e) {
  if (e instanceof GatewayError) return e;
  const message = errorMessage(e);
  const name = str(e?.name);
  const code = str(e?.code).toLowerCase();
  const text = `${code} ${message}`.toLowerCase();
  if (name === "AuthenticationError" || e?.status === 401 || /unauthenticated|invalid (user )?api key/.test(text)) {
    return new GatewayError(401, `Grok Build rejected the saved sign-in (${message}). Sign in with Grok Build again in DroidProxy.`, "signed_out");
  }
  if (name === "RateLimitError" || e?.status === 429 || /resource_exhausted|rate.?limit|usage limit|out of usage/.test(text)) {
    return new GatewayError(429, `Grok Build: ${message}`, "rate_limit_exceeded");
  }
  if (/context (length|window)|too many tokens|prompt is too long|input is too long/.test(text)) {
    return new GatewayError(400, `Grok Build: ${message}`, "context_length_exceeded");
  }
  if (/cannot use this model|unknown model|model.*not (found|available)/.test(text)) {
    return new GatewayError(404, `Grok Build: ${message}`, "model_not_found");
  }
  if (/permission_denied|permission denied/.test(text) || e?.status === 403) {
    return new GatewayError(403, `Grok Build: ${message}`, "permission_denied");
  }
  if (name === "ConfigurationError" || /invalid_argument/.test(text)) {
    return new GatewayError(400, `Grok Build: ${message}`, "invalid_request_error");
  }
  return new GatewayError(502, `Grok Build: ${message}`, code || "upstream_error");
}

function errorBody(err) {
  const type = err.status === 401 ? "authentication_error" : err.status === 429 ? "rate_limit_error" : err.status < 500 ? "invalid_request_error" : "server_error";
  return { error: { message: err.message, type, code: err.code, param: null } };
}

// ---------------------------------------------------------------------------
// Model selection

let catalogCache = null;
let platformPromise = null;
let localStore = null;

function getStore(sdk) {
  if (!localStore) localStore = new sdk.JsonlLocalAgentStore(storeDir);
  return localStore;
}

async function loadCatalog(sdk, apiKey) {
  const key = sha(apiKey);
  if (catalogCache && catalogCache.key === key && Date.now() - catalogCache.at < CATALOG_TTL_MS) return catalogCache.models;
  let models = null;
  // Local runs are checked against a different list than Cursor.models.list,
  // so read that list when this SDK version exposes it.
  try {
    if (typeof sdk.createAgentPlatform === "function") {
      platformPromise ||= sdk.createAgentPlatform({ localStore: getStore(sdk), workspaceRef: workDir });
      const platform = await platformPromise;
      if (typeof platform.listModelsForLocalValidation === "function") {
        models = await platform.listModelsForLocalValidation(apiKey, undefined, false);
      }
    }
  } catch (e) {
    platformPromise = null;
    if (e?.name === "AuthenticationError") throw e;
    log(`local model list unavailable: ${errorMessage(e)}`);
  }
  if (!Array.isArray(models) || models.length === 0) {
    try {
      models = await sdk.Cursor.models.list({ apiKey });
    } catch (e) {
      if (e?.name === "AuthenticationError") throw e;
      log(`model list unavailable: ${errorMessage(e)}`);
      models = [];
    }
  }
  if (models.length) {
    catalogCache = { key, at: Date.now(), models };
    log(`models: ${models.map((m) => m.id).join(", ")}`);
  }
  return models;
}

const EFFORTS = ["none", "minimal", "low", "medium", "high", "xhigh", "max"];
const isEffortParam = (p) => /effort|reasoning/i.test(p);
const isContextParam = (p) => /context/i.test(p);
const isFastParam = (p) => /fast|speed/i.test(p);

function normalizeEffort(effort) {
  const e = str(effort).toLowerCase().replace(/[-_ ]/g, "");
  if (e === "off") return "none";
  if (e === "extrahigh") return "xhigh";
  if (e === "dynamic" || e === "auto" || e === "default") return "";
  return EFFORTS.includes(e) ? e : "";
}

function nearestEffort(wanted, values) {
  const target = EFFORTS.indexOf(wanted);
  let best = null;
  let bestDistance = Infinity;
  for (const value of values) {
    const rank = EFFORTS.indexOf(normalizeEffort(value));
    if (rank < 0) continue;
    if (rank === 0 && target !== 0) continue;
    // On a tie the higher level wins, so xhigh becomes max.
    const distance = Math.abs(rank - target) - (rank > target ? 0.5 : 0);
    if (distance < bestDistance) {
      best = value;
      bestDistance = distance;
    }
  }
  return best;
}

function contextTokens(value) {
  const m = /^(\d+(?:\.\d+)?)\s*([km])?/i.exec(String(value));
  if (!m) return 0;
  const unit = (m[2] || "").toLowerCase();
  return Number(m[1]) * (unit === "m" ? 1e6 : unit === "k" ? 1e3 : 1);
}

function findModel(models, requested) {
  const wanted = requested.toLowerCase();
  const names = wanted.startsWith("grok-5") ? [wanted, "grok-5-beta", "grok-5"] : [wanted];
  for (const name of names) {
    const hit = models.find((m) => str(m.id).toLowerCase() === name || (m.aliases || []).some((a) => str(a).toLowerCase() === name));
    if (hit) return hit;
  }
  if (wanted.startsWith("grok-5")) return models.find((m) => /^grok-5(\b|[-.])/i.test(str(m.id))) || null;
  return null;
}

function pickVariant(model, { effort, fast, tokens }) {
  const variants = (model.variants || []).filter((v) => Array.isArray(v.params));
  if (!variants.length) {
    const params = [];
    for (const p of model.parameters || []) {
      const values = (p.values || []).map((v) => v.value);
      if (isEffortParam(p.id) && effort) {
        const v = nearestEffort(effort, values);
        if (v) params.push({ id: p.id, value: v });
      } else if (isFastParam(p.id)) {
        const v = values.find((x) => isFastValue(x) === fast);
        if (v) params.push({ id: p.id, value: v });
      }
    }
    return params.length ? { id: model.id, params } : { id: model.id };
  }
  const valueOf = (v, test) => v.params.find((p) => test(p.id))?.value;
  const efforts = [...new Set(variants.map((v) => valueOf(v, isEffortParam)).filter(Boolean))];
  const target = effort ? nearestEffort(effort, efforts) : null;
  const fallback = variants.find((v) => v.isDefault) || variants[0];
  const score = (v) => {
    let s = 0;
    if (target && valueOf(v, isEffortParam) === target) s += 1000;
    const f = valueOf(v, isFastParam);
    if (f !== undefined && isFastValue(f) === fast) s += 500;
    // Grok bills long context by actual input length, and Droid expects the
    // full window, so take the largest one. A window that needs Max Mode is
    // used only once the conversation is large.
    const ctx = contextTokens(valueOf(v, isContextParam) || "");
    if (v.isMaxMode && tokens < 150000) s -= 100;
    s += ctx / 1e5;
    if (v === fallback) s += 1;
    for (const p of v.params) {
      if (fallback.params.some((q) => q.id === p.id && q.value === p.value)) s += 0.1;
    }
    return s;
  };
  const best = variants.reduce((a, b) => (score(b) > score(a) ? b : a));
  const selection = { id: model.id, params: best.params.map((p) => ({ id: p.id, value: p.value })) };
  if (best.isMaxMode) selection.maxMode = true;
  return selection;
}

function isFastValue(value) {
  return ["true", "fast", "on", "1"].includes(String(value).toLowerCase());
}

// Returns the selections to try, best first.
async function selectModels(sdk, apiKey, req, tokens) {
  let requested = req.model.replace(/^.*\//, "");
  let fast = false;
  if (/-build-fast$/.test(requested)) {
    requested = requested.replace(/-build-fast$/, "");
    fast = true;
  }
  const effort = normalizeEffort(req.effort);
  const models = await loadCatalog(sdk, apiKey);
  const model = findModel(models, requested);
  if (model) {
    const selection = pickVariant(model, { effort, fast, tokens });
    return selection.params ? [selection, { id: model.id }] : [selection];
  }
  const guess = [];
  if (effort) guess.push({ id: "reasoning_effort", value: requested.startsWith("grok-5") ? nearestEffort(effort, ["low", "medium", "high", "max"]) : effort });
  if (fast) guess.push({ id: "fast", value: "true" });
  return guess.length ? [{ id: requested, params: guess }, { id: requested }] : [{ id: requested }];
}

function unavailableModelError(err, requested) {
  if (err.code !== "model_not_found") return err;
  const name = requested.startsWith("grok-5") ? "Grok 5" : requested;
  return new GatewayError(404, `Your Grok Build account does not offer ${name} through the Grok Build SDK yet. Check that you signed in to DroidProxy with the account that has it. (${err.message.slice(0, 600)})`, "model_not_found");
}

// ---------------------------------------------------------------------------
// Request parsing

function parseImage(url) {
  const m = /^data:([^;,]+);base64,([\s\S]*)$/.exec(str(url));
  return m ? { mimeType: m[1], data: m[2] } : null;
}

function parseContent(content) {
  const out = { text: "", images: [] };
  if (typeof content === "string") {
    out.text = content;
    return out;
  }
  if (!Array.isArray(content)) {
    if (content != null) out.text = JSON.stringify(content);
    return out;
  }
  const parts = [];
  for (const part of content) {
    if (typeof part === "string") { parts.push(part); continue; }
    if (!isObject(part)) continue;
    if (typeof part.text === "string") { parts.push(part.text); continue; }
    if (typeof part.refusal === "string") { parts.push(part.refusal); continue; }
    if (part.type === "input_image" || part.type === "image_url" || part.type === "image") {
      const url = typeof part.image_url === "string" ? part.image_url : part.image_url?.url || part.url;
      const image = parseImage(url);
      if (image) out.images.push(image);
      else parts.push(url ? `[image: ${url}]` : "[image omitted]");
      continue;
    }
    if (part.type === "input_file" || part.type === "file") {
      const file = part.file || part;
      const data = parseImage(file.file_data);
      if (data && /^text\/|json|xml/.test(data.mimeType)) parts.push(Buffer.from(data.data, "base64").toString("utf8"));
      else parts.push(`[attached file ${str(file.filename) || ""} cannot be read here]`);
    }
  }
  out.text = parts.join("\n");
  return out;
}

function messageItem(role, content) {
  const c = parseContent(content);
  const r = role === "assistant" ? "assistant" : role === "system" || role === "developer" ? "system" : "user";
  return { kind: r, text: c.text, images: c.images };
}

function parseTools(tools, out = new Map()) {
  for (const tool of Array.isArray(tools) ? tools : []) {
    if (!isObject(tool)) continue;
    if (tool.type === "namespace") { parseTools(tool.tools, out); continue; }
    const def = isObject(tool.function) ? tool.function : isObject(tool.custom) ? { ...tool, ...tool.custom } : tool;
    const name = str(def.name);
    if (!name) continue;
    const type = tool.type || "function";
    if (type !== "function" && type !== "custom") continue;
    let schema = def.parameters || def.input_schema || def.inputSchema;
    const freeform = type === "custom" && !isObject(schema);
    if (freeform) {
      const grammar = str(def.format?.definition || def.format?.syntax?.definition);
      schema = { type: "object", properties: { input: { type: "string", description: grammar ? `Raw input for this tool. Format:\n${grammar}` : "Raw input for this tool." } }, required: ["input"] };
    } else if (!isObject(schema)) {
      schema = { type: "object", properties: {} };
    } else {
      schema = { ...schema };
      delete schema.$schema;
      if (!schema.type) schema.type = "object";
      if (schema.type === "object" && !schema.properties) schema.properties = {};
    }
    out.set(name, { name, description: str(def.description), schema, custom: type === "custom", freeform });
  }
  return out;
}

function parseRequest(body, protocol) {
  if (!isObject(body)) throw new GatewayError(400, "The request body must be a JSON object.", "invalid_request_error");
  const model = str(body.model);
  if (!model) throw new GatewayError(400, "The request has no model.", "invalid_request_error");
  const items = [];
  const tools = parseTools(body.tools);
  let format = null;
  if (protocol === "chat") {
    for (const m of Array.isArray(body.messages) ? body.messages : []) {
      if (!isObject(m)) continue;
      if (m.role === "tool") {
        items.push({ kind: "result", callId: str(m.tool_call_id), ...parseContent(m.content) });
        continue;
      }
      const item = messageItem(m.role, m.content);
      if (item.text || item.images.length || !m.tool_calls) items.push(item);
      for (const call of Array.isArray(m.tool_calls) ? m.tool_calls : []) {
        items.push({ kind: "call", callId: str(call.id), name: str(call.function?.name), args: str(call.function?.arguments) || "{}" });
      }
    }
    if (body.response_format?.type === "json_schema") format = body.response_format.json_schema?.schema || {};
    else if (body.response_format?.type === "json_object") format = {};
  } else {
    if (str(body.instructions)) items.push(messageItem("system", body.instructions));
    const input = typeof body.input === "string" ? [{ role: "user", content: body.input }] : Array.isArray(body.input) ? body.input : [];
    for (const it of input) {
      if (!isObject(it)) continue;
      const type = it.type || (it.role ? "message" : "");
      if (type === "message") items.push(messageItem(it.role, it.content));
      else if (type === "function_call") items.push({ kind: "call", callId: str(it.call_id || it.id), name: str(it.name), args: str(it.arguments) || "{}" });
      else if (type === "custom_tool_call") items.push({ kind: "call", callId: str(it.call_id || it.id), name: str(it.name), args: str(it.input) });
      else if (type === "function_call_output" || type === "custom_tool_call_output") items.push({ kind: "result", callId: str(it.call_id), ...parseContent(it.output) });
      else if (type === "additional_tools" || type === "tool_search_output") parseTools(it.tools, tools);
    }
    const f = body.text?.format;
    if (f?.type === "json_schema") format = f.schema || {};
    else if (f?.type === "json_object") format = {};
  }
  if (body.tool_choice === "none") tools.clear();
  let forced = "";
  if (isObject(body.tool_choice)) forced = str(body.tool_choice.name || body.tool_choice.function?.name);
  else if (body.tool_choice === "required") forced = "*";
  return {
    protocol,
    model,
    items,
    tools,
    format,
    forced,
    stream: body.stream === true,
    includeUsage: body.stream_options?.include_usage === true,
    effort: str(body.reasoning?.effort || body.reasoning_effort),
    sessionKey: str(body.prompt_cache_key || body.user),
  };
}

// ---------------------------------------------------------------------------
// Prompt building

function itemKey(item) {
  if (item.kind === "call") return `call:${item.callId}:${item.name}:${sha(item.args)}`;
  const images = item.images.map((i) => sha(i.data).slice(0, 12)).join(",");
  if (item.kind === "result") return `result:${item.callId}:${sha(item.text)}:${images}`;
  return `${item.kind}:${sha(item.text.trim())}:${images}`;
}

function estimateTokens(items, tools) {
  let chars = 0;
  for (const it of items) chars += (it.text || it.args || "").length + (it.images?.length || 0) * 4000;
  for (const t of tools.values()) chars += t.description.length + JSON.stringify(t.schema).length;
  return Math.ceil(chars / 3.5);
}

function renderItems(items) {
  const names = new Map();
  return items.map((it) => {
    switch (it.kind) {
      case "system": return `<instructions>\n${it.text}\n</instructions>`;
      case "user": return `<user>\n${it.text}${it.images.length ? `\n[${it.images.length} image(s) attached]` : ""}\n</user>`;
      case "assistant": return `<assistant>\n${it.text}\n</assistant>`;
      case "call":
        names.set(it.callId, it.name);
        return `<tool_call id="${it.callId}" name="${it.name}">\n${it.args}\n</tool_call>`;
      case "result": return `<tool_result id="${it.callId}"${names.has(it.callId) ? ` name="${names.get(it.callId)}"` : ""}>\n${it.text}\n</tool_result>`;
      default: return "";
    }
  }).join("\n\n");
}

function guidance(req) {
  const lines = [];
  if (req.tools.size) {
    lines.push("You are the model behind another coding client. Follow that client's instructions below. Its tools are provided to you on the custom-user-tools MCP server. Use only those tools to read files, edit files or run commands. When the instructions mention a tool name, they mean the provided tool with that name. Answer the user directly.");
  } else {
    lines.push("Follow the instructions below and answer the user directly. You have no tools in this conversation.");
  }
  return lines.join("\n");
}

// The SDK enforces object schemas itself; anything else is asked for in the prompt.
function outputSchema(req) {
  if (!req.format) return null;
  if (!Object.keys(req.format).length) return { type: "object" };
  return req.format.type === "object" ? req.format : null;
}

function constraints(req) {
  const lines = [];
  if (req.forced === "*") lines.push("You must call one of the provided tools in this turn.");
  else if (req.forced) lines.push(`You must call the tool "${req.forced}" in this turn.`);
  if (req.format && !outputSchema(req)) {
    lines.push(Object.keys(req.format).length ? `Reply with only a JSON value that matches this JSON Schema:\n${JSON.stringify(req.format)}` : "Reply with only a JSON object.");
  }
  return lines.join("\n\n");
}

function buildMessage(parts, images) {
  const text = parts.filter(Boolean).join("\n\n") || "Continue.";
  return images.length ? { text, images: images.slice(-10) } : text;
}

function coldMessage(req) {
  const items = req.items;
  const hasHistory = items.some((it) => it.kind === "assistant" || it.kind === "call" || it.kind === "result");
  const images = items.flatMap((it) => it.images || []);
  if (!hasHistory) {
    const system = items.filter((it) => it.kind === "system").map((it) => it.text).join("\n\n");
    const user = items.filter((it) => it.kind === "user").map((it) => it.text).join("\n\n");
    return buildMessage([guidance(req), system && `<instructions>\n${system}\n</instructions>`, constraints(req), `<user>\n${user}\n</user>`], images);
  }
  const last = items[items.length - 1];
  const tail = last?.kind === "result"
    ? "The conversation above is in progress. Continue from the latest tool results without repeating work that is already done."
    : "The conversation above is in progress. Respond to the latest message.";
  return buildMessage([guidance(req), `<conversation>\n${renderItems(items)}\n</conversation>`, constraints(req), tail], images);
}

function followUpMessage(req, items) {
  const images = items.flatMap((it) => it.images || []);
  const text = items.map((it) => (it.kind === "system" ? `<instructions>\n${it.text}\n</instructions>` : it.text)).join("\n\n");
  return buildMessage([constraints(req), text], images);
}

function workspaceOf(items) {
  for (const it of items.slice(0, 6)) {
    const text = it.text || "";
    const m = /% pwd\n([^\n]+)/.exec(text) || /(?:Current working directory|Working directory|cwd)[:\s]+`?((?:\/|[A-Za-z]:\\)[^\n`<]*)/i.exec(text) || /<cwd>([^<]+)<\/cwd>/.exec(text);
    const dir = m?.[1]?.trim();
    if (dir && (dir.startsWith("/") || /^[A-Za-z]:\\/.test(dir))) return dir;
  }
  return null;
}

// ---------------------------------------------------------------------------
// Sessions

const sessions = new Set();

function resetSessions() {
  for (const s of [...sessions]) s.dispose();
}

function sweepSessions() {
  const now = Date.now();
  for (const s of [...sessions]) {
    if (s.state === "idle" && now - s.touched > IDLE_TTL_MS) s.dispose();
    else if (s.state === "parked" && now - s.touched > PARKED_TTL_MS) s.dispose();
  }
  const spare = [...sessions].filter((s) => s.state !== "running").sort((a, b) => a.touched - b.touched);
  while (sessions.size > MAX_SESSIONS && spare.length) spare.shift().dispose();
}

function toolResult(result) {
  const content = [];
  if (result.text || !result.images.length) content.push({ type: "text", text: result.text || "(no output)" });
  for (const img of result.images) content.push({ type: "image", data: img.data, mimeType: img.mimeType });
  return { content };
}

class Session {
  constructor(sdk, req, authKey) {
    this.sdk = sdk;
    this.model = req.model;
    this.sessionKey = req.sessionKey;
    this.authKey = authKey;
    this.state = "running";
    this.touched = Date.now();
    this.tools = req.tools;
    this.exposed = new Set();
    this.queue = [];
    this.wake = null;
    this.outstanding = new Map();
    this.history = [];
    this.reply = null;
    this.usage = null;
    this.contextUsed = 0;
    this.repairs = 0;
    this.run = null;
    this.agent = null;
    this.generation = 0;
    sessions.add(this);
  }

  push(event) {
    this.queue.push(event);
    this.wake?.();
  }

  customTools() {
    const out = {};
    this.exposed = new Set(this.tools.keys());
    for (const tool of this.tools.values()) {
      out[tool.name] = {
        description: tool.description || tool.name,
        inputSchema: tool.schema,
        execute: async (args, ctx) => this.execute(tool.name, args, ctx),
      };
    }
    return out;
  }

  async create(apiKey, selection, req) {
    const hasTools = this.tools.size > 0;
    const local = {
      cwd: workDir,
      settingSources: [],
      store: getStore(this.sdk),
      onToolApproval: async () => ({ kind: "rejected", reason: "Use only the provided tools." }),
      resourceProviderOptions: { suppressDefaultShellExecutor: true },
    };
    if (hasTools) local.customTools = this.customTools();
    const workspace = workspaceOf(req.items);
    if (workspace) local.reportedWorkspacePath = workspace;
    this.selection = selection;
    this.agent = await this.sdk.Agent.create({ apiKey, name: "DroidProxy", model: selection, tools: hasTools ? ["mcp"] : [], local });
  }

  ensureOpen() {
    if (this.state === "closed") throw new GatewayError(502, "The Grok Build session was closed. Try again.", "session_closed");
  }

  async send(req, message, selection) {
    this.ensureOpen();
    this.forced = req.forced;
    this.schema = outputSchema(req);
    const generation = ++this.generation;
    this.state = "running";
    this.queue = [];
    this.listed = 0;
    this.internalDone = 0;
    this.pendingUsage = [];
    this.sawText = false;
    const options = {
      onDelta: ({ update }) => {
        if (generation === this.generation) this.onDelta(update);
      },
    };
    if (selection) {
      options.model = selection;
      this.selection = selection;
    }
    if (this.tools.size && this.sent) options.local = { customTools: this.customTools() };
    this.sent = true;
    let run;
    if (this.schema) {
      try {
        run = await this.agent.send(message, { ...options, outputSchema: this.schema });
      } catch (e) {
        if (e?.name !== "ConfigurationError") throw e;
        log(`output schema not accepted: ${errorMessage(e)}`);
        this.schema = null;
        const ask = `Reply with only a JSON value that matches this JSON Schema:\n${JSON.stringify(req.format)}\n\n`;
        message = typeof message === "string" ? ask + message : { ...message, text: ask + message.text };
      }
    }
    run ||= await this.agent.send(message, options);
    if (this.state === "closed") {
      try { await run.cancel(); } catch {}
      this.ensureOpen();
    }
    this.run = run;
    run.wait().then(
      (result) => { if (generation === this.generation) this.push({ type: "end", result }); },
      (error) => { if (generation === this.generation) this.push({ type: "end", error }); },
    );
  }

  onDelta(u) {
    switch (u?.type) {
      case "text-delta":
        if (u.text) { this.sawText = true; this.push({ type: "text", text: u.text }); }
        break;
      case "thinking-delta":
        if (u.text) this.push({ type: "thinking", text: u.text });
        break;
      case "tool-requests-listed":
        this.listed = u.callCount || 0;
        this.internalDone = 0;
        this.wake?.();
        break;
      case "tool-call-completed":
        this.internalDone++;
        this.wake?.();
        break;
      case "model-call-completed":
        if (u.usage) {
          this.usage = u.usage;
          this.contextUsed = (u.usage.inputTokens || 0) + (u.usage.outputTokens || 0);
          this.pendingUsage.push(u.usage);
        }
        break;
      case "turn-ended":
        if (!this.usage && u.usage) {
          this.usage = u.usage;
          this.contextUsed = (u.usage.inputTokens || 0) + (u.usage.outputTokens || 0);
        }
        break;
    }
  }

  async execute(name, args, ctx) {
    const tool = this.tools.get(name);
    const input = isObject(args) ? { ...args } : {};
    if (!tool) return { content: [{ type: "text", text: `The tool "${name}" is not available now.` }], isError: true };
    if (this.forced && this.forced !== "*" && this.forced !== name) {
      return { content: [{ type: "text", text: `This turn must call "${this.forced}".` }], isError: true };
    }
    if (["Execute", "Bash", "Shell"].includes(name) && tool.schema.properties?.command && !input.command) {
      for (const alias of ["cmd", "shell", "input", "script"]) {
        if (typeof input[alias] === "string") { input.command = input[alias]; delete input[alias]; break; }
      }
    }
    const required = Array.isArray(tool.schema.required) ? tool.schema.required : [];
    const missing = required.filter((k) => input[k] === undefined);
    if (missing.length && this.repairs < MAX_REPAIRS) {
      this.repairs++;
      return { content: [{ type: "text", text: `Missing required parameter(s): ${missing.join(", ")}. Call ${name} again with them.` }], isError: true };
    }
    this.repairs = 0;
    return new Promise((resolve) => {
      const call = { type: "call", callId: id("call"), name, args: input, tool, resolve };
      ctx?.signal?.addEventListener?.("abort", () => {
        call.aborted = true;
        resolve({ content: [{ type: "text", text: "Cancelled." }], isError: true });
      }, { once: true });
      this.push(call);
    });
  }

  // Collects output until the run ends or a batch of tool calls is ready.
  async collect(sink) {
    const calls = [];
    let firstCall = 0;
    let lastCall = 0;
    let text = "";
    for (;;) {
      while (this.queue.length) {
        const ev = this.queue.shift();
        if (ev.type === "text") {
          text += ev.text;
          if (!this.schema) sink.text(ev.text);
        }
        else if (ev.type === "thinking") sink.thinking(ev.text);
        else if (ev.type === "call") {
          if (ev.aborted) continue;
          calls.push(ev);
          lastCall = Date.now();
          firstCall ||= lastCall;
        } else if (ev.type === "end") {
          if (calls.length) { this.queue.unshift(ev); return { calls, text, done: false }; }
          return { calls, text, done: true, result: ev.result, error: ev.error };
        }
      }
      let wait = KEEPALIVE_MS;
      if (calls.length) {
        const now = Date.now();
        const complete = this.listed > 0 && calls.length + this.internalDone >= this.listed;
        const settle = complete ? 30 : this.listed > 0 ? BATCH_SETTLE_MS * 4 : BATCH_SETTLE_MS;
        wait = Math.min(lastCall + settle, firstCall + BATCH_MAX_MS) - now;
        if (wait <= 0) {
          this.listed = 0;
          return { calls, text, done: false };
        }
      }
      if (sink.closed) throw new GatewayError(499, "Client disconnected", "cancelled");
      this.ensureOpen();
      await new Promise((resolve) => {
        const timer = setTimeout(() => { if (!calls.length) sink.keepalive(); resolve(); }, wait);
        this.wake = () => { clearTimeout(timer); this.wake = null; resolve(); };
      });
      this.wake = null;
      if (sink.closed) throw new GatewayError(499, "Client disconnected", "cancelled");
    }
  }

  resume(results, extra, newTools) {
    this.tools = newTools.size ? newTools : this.tools;
    this.forced = "";
    const notes = [];
    for (const it of extra) if (it.text) notes.push(it.kind === "system" ? `<instructions>\n${it.text}\n</instructions>` : `The user sent this message:\n${it.text}`);
    const extraImages = extra.flatMap((it) => it.images || []);
    const calls = [...this.outstanding.values()];
    this.outstanding.clear();
    this.state = "running";
    this.listed = 0;
    this.internalDone = 0;
    this.pendingUsage = [];
    calls.forEach((call, i) => {
      const r = results.get(call.callId);
      const result = { text: r.text, images: [...r.images] };
      if (i === calls.length - 1) {
        if (notes.length) result.text = [result.text, ...notes].join("\n\n");
        result.images.push(...extraImages);
      }
      call.resolve(toolResult(result));
    });
  }

  dispose() {
    if (this.state === "closed") return;
    this.state = "closed";
    this.generation++;
    sessions.delete(this);
    this.wake?.();
    for (const call of [...this.outstanding.values(), ...this.queue.filter((e) => e.type === "call")]) {
      call.resolve({ content: [{ type: "text", text: "Cancelled." }], isError: true });
    }
    this.outstanding.clear();
    const { run, agent, sdk } = this;
    (async () => {
      try { if (run && run.status === "running") await run.cancel(); } catch {}
      try { agent?.close(); } catch {}
      try { if (agent) await sdk.Agent.delete(agent.agentId, { cwd: workDir, store: getStore(sdk) }); } catch {}
    })();
  }
}

function findContinuation(req, authKey) {
  const items = req.items;
  let start = items.length;
  while (start > 0 && ["result", "user", "system"].includes(items[start - 1].kind)) start--;
  const tail = items.slice(start);
  const results = new Map(tail.filter((it) => it.kind === "result").map((it) => [it.callId, it]));

  for (const s of sessions) {
    if (s.authKey !== authKey || s.model !== req.model) continue;
    if (s.state === "parked" && results.size) {
      const ids = [...s.outstanding.keys()];
      if (!ids.some((c) => results.has(c))) continue;
      // A run's tool list is fixed, so tools Droid loads mid-turn need a new run.
      const added = [...req.tools.keys()].some((n) => !s.exposed.has(n));
      const alive = s.run?.status !== "error" && s.run?.status !== "cancelled" && ![...s.outstanding.values()].some((c) => c.aborted);
      if (alive && ids.every((c) => results.has(c)) && results.size === ids.length && !added && req.tools.size) {
        const seen = new Set(s.history);
        const changed = items.slice(0, start).filter((it) => it.kind === "system" && !seen.has(itemKey(it)));
        return { session: s, results, extra: [...changed, ...tail.filter((it) => it.kind !== "result")] };
      }
      s.dispose();
      return null;
    }
  }
  if (results.size) return null;

  for (const s of sessions) {
    if (s.state !== "idle" || s.authKey !== authKey || s.model !== req.model) continue;
    if (s.sessionKey && req.sessionKey && s.sessionKey !== req.sessionKey) continue;
    if ((s.tools.size > 0) !== (req.tools.size > 0)) continue;
    const n = s.history.length;
    if (items.length <= n + 1) continue;
    if (!s.history.every((k, i) => k === itemKey(items[i]))) continue;
    let i = n;
    let reply = "";
    while (i < items.length && items[i].kind === "assistant") reply += items[i++].text;
    if (reply.trim() !== s.reply.trim()) continue;
    const rest = items.slice(i);
    if (rest.length && rest.some((it) => it.kind === "user") && rest.every((it) => it.kind === "user" || it.kind === "system")) {
      return { session: s, followUp: rest };
    }
  }
  return null;
}

// ---------------------------------------------------------------------------
// Response writers

function usageFor(session, req, outputChars) {
  const u = session.usage;
  const estimate = estimateTokens(req.items, req.tools);
  const outEstimate = Math.max(1, Math.ceil(outputChars / 3.5));
  if (!u) return { input: estimate, output: outEstimate, cached: 0, reasoning: 0 };
  const pending = session.pendingUsage || [];
  const last = pending[pending.length - 1] || u;
  return {
    input: last.inputTokens || estimate,
    output: pending.length ? pending.reduce((a, p) => a + (p.outputTokens || 0), 0) : outEstimate,
    cached: last.cacheReadTokens || 0,
    reasoning: pending.reduce((a, p) => a + (p.reasoningTokens || 0), 0),
  };
}

function callPayload(call) {
  if (call.tool.freeform) return typeof call.args.input === "string" ? call.args.input : JSON.stringify(call.args.input ?? "");
  return JSON.stringify(call.args);
}

class Sink {
  constructor(req, res) {
    this.req = req;
    this.res = res;
    this.started = false;
    this.closed = false;
    this.emitted = false;
    this.outputChars = 0;
    this.timer = req.stream ? setTimeout(() => this.keepalive(), KEEPALIVE_MS) : null;
    res.on("close", () => {
      clearTimeout(this.timer);
      if (!res.writableFinished) {
        this.closed = true;
        this.onClose?.();
      }
    });
  }
  begin() {
    if (this.started || !this.req.stream) return;
    this.started = true;
    this.res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache", Connection: "close" });
    this.onBegin();
  }
  onBegin() {}
  keepalive() {
    if (!this.req.stream || this.closed) return;
    this.begin();
    this.res.write(": keepalive\n\n");
  }
  json(status, body) {
    clearTimeout(this.timer);
    sendJson(this.res, status, body);
  }
  fail(err) {
    clearTimeout(this.timer);
    if (this.closed) return;
    if (!this.started) return this.json(err.status, errorBody(err));
    this.failStream(err);
    this.res.end();
  }
}

class ResponsesSink extends Sink {
  constructor(req, res) {
    super(req, res);
    this.id = id("resp");
    this.created = Math.floor(Date.now() / 1000);
    this.seq = 0;
    this.output = [];
    this.open = null;
  }
  response(status, extra = {}) {
    return {
      id: this.id, object: "response", created_at: this.created, status, error: null, incomplete_details: null,
      instructions: null, model: this.req.model, output: this.output, parallel_tool_calls: true,
      tool_choice: "auto", tools: [], usage: null, ...extra,
    };
  }
  event(type, data) {
    if (!this.req.stream || this.closed) return;
    this.begin();
    this.res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: this.seq++, ...data })}\n\n`);
  }
  onBegin() {
    this.event("response.created", { response: this.response("in_progress") });
    this.event("response.in_progress", { response: this.response("in_progress") });
  }
  closeItem() {
    const o = this.open;
    if (!o) return;
    this.open = null;
    const at = { item_id: o.item.id, output_index: o.index };
    if (o.kind === "text") {
      const part = { type: "output_text", text: o.text, annotations: [] };
      this.event("response.output_text.done", { ...at, content_index: 0, text: o.text });
      this.event("response.content_part.done", { ...at, content_index: 0, part });
      o.item = { ...o.item, status: "completed", content: [part] };
    } else {
      const part = { type: "summary_text", text: o.text };
      this.event("response.reasoning_summary_text.done", { ...at, summary_index: 0, text: o.text });
      this.event("response.reasoning_summary_part.done", { ...at, summary_index: 0, part });
      o.item = { ...o.item, summary: [part] };
    }
    this.output.push(o.item);
    this.event("response.output_item.done", { output_index: o.index, item: o.item });
  }
  delta(kind, text) {
    this.emitted = true;
    this.outputChars += text.length;
    if (this.open?.kind !== kind) {
      this.closeItem();
      const item = kind === "text"
        ? { id: id("msg"), type: "message", status: "in_progress", role: "assistant", content: [] }
        : { id: id("rs"), type: "reasoning", summary: [] };
      this.open = { kind, item, index: this.output.length, text: "" };
      const at = { item_id: item.id, output_index: this.open.index };
      this.event("response.output_item.added", { output_index: this.open.index, item });
      if (kind === "text") this.event("response.content_part.added", { ...at, content_index: 0, part: { type: "output_text", text: "", annotations: [] } });
      else this.event("response.reasoning_summary_part.added", { ...at, summary_index: 0, part: { type: "summary_text", text: "" } });
    }
    this.open.text += text;
    const at = { item_id: this.open.item.id, output_index: this.open.index };
    if (kind === "text") this.event("response.output_text.delta", { ...at, content_index: 0, delta: text });
    else this.event("response.reasoning_summary_text.delta", { ...at, summary_index: 0, delta: text });
  }
  text(t) { this.delta("text", t); }
  thinking(t) { this.delta("thinking", t); }
  call(call) {
    this.emitted = true;
    this.closeItem();
    const payload = callPayload(call);
    this.outputChars += payload.length;
    const index = this.output.length;
    const custom = call.tool.custom;
    const field = custom ? "input" : "arguments";
    const kind = custom ? "custom_tool_call" : "function_call";
    const item = { id: id(custom ? "ctc" : "fc"), type: kind, status: "completed", call_id: call.callId, name: call.name, [field]: payload };
    const at = { item_id: item.id, output_index: index };
    const ev = custom ? "response.custom_tool_call_input" : "response.function_call_arguments";
    this.event("response.output_item.added", { output_index: index, item: { ...item, status: "in_progress", [field]: "" } });
    this.event(`${ev}.delta`, { ...at, delta: payload });
    this.event(`${ev}.done`, { ...at, [field]: payload });
    this.output.push(item);
    this.event("response.output_item.done", { output_index: index, item });
  }
  finish(u) {
    this.closeItem();
    clearTimeout(this.timer);
    const usage = {
      input_tokens: u.input, input_tokens_details: { cached_tokens: u.cached },
      output_tokens: u.output, output_tokens_details: { reasoning_tokens: u.reasoning },
      total_tokens: u.input + u.output,
    };
    const response = this.response("completed", { usage });
    if (!this.req.stream) return this.json(200, response);
    this.event("response.completed", { response });
    this.res.end();
  }
  failStream(err) {
    this.event("response.failed", { response: this.response("failed", { error: { code: err.code, message: err.message } }) });
  }
}

class ChatSink extends Sink {
  constructor(req, res) {
    super(req, res);
    this.id = id("chatcmpl");
    this.created = Math.floor(Date.now() / 1000);
    this.content = "";
    this.reasoning = "";
    this.calls = [];
  }
  chunk(delta, finish = null, extra = {}) {
    if (!this.req.stream || this.closed) return;
    this.begin();
    this.res.write(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: this.created, model: this.req.model, choices: [{ index: 0, delta, finish_reason: finish }], ...extra })}\n\n`);
  }
  onBegin() { this.chunk({ role: "assistant", content: "" }); }
  text(t) { this.emitted = true; this.outputChars += t.length; this.content += t; this.chunk({ content: t }); }
  thinking(t) { this.emitted = true; this.outputChars += t.length; this.reasoning += t; this.chunk({ reasoning_content: t }); }
  call(call) {
    this.emitted = true;
    const args = JSON.stringify(call.args);
    this.outputChars += args.length;
    const tc = { id: call.callId, type: "function", function: { name: call.name, arguments: args } };
    this.chunk({ tool_calls: [{ index: this.calls.length, ...tc }] });
    this.calls.push(tc);
  }
  finish(u) {
    clearTimeout(this.timer);
    const usage = {
      prompt_tokens: u.input, completion_tokens: u.output, total_tokens: u.input + u.output,
      prompt_tokens_details: { cached_tokens: u.cached }, completion_tokens_details: { reasoning_tokens: u.reasoning },
    };
    const reason = this.calls.length ? "tool_calls" : "stop";
    if (!this.req.stream) {
      const message = { role: "assistant", content: this.content || (this.calls.length ? null : "") };
      if (this.reasoning) message.reasoning_content = this.reasoning;
      if (this.calls.length) message.tool_calls = this.calls;
      return this.json(200, { id: this.id, object: "chat.completion", created: this.created, model: this.req.model, choices: [{ index: 0, message, finish_reason: reason }], usage });
    }
    this.chunk({}, reason);
    if (this.req.includeUsage) {
      this.res.write(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: this.created, model: this.req.model, choices: [], usage })}\n\n`);
    }
    this.res.end("data: [DONE]\n\n");
  }
  failStream(err) {
    this.res.write(`data: ${JSON.stringify(errorBody(err))}\n\ndata: [DONE]\n\n`);
  }
}

// ---------------------------------------------------------------------------
// Request handling

function outcomeError(outcome) {
  if (outcome.error) return outcome.error;
  const r = outcome.result;
  if (r?.status === "finished") return null;
  if (r?.status === "cancelled") return new GatewayError(502, "The Grok Build run was cancelled.", "cancelled");
  return r?.error || new Error(`The Grok Build run ended with status ${r?.status || "unknown"}.`);
}

function isSelectionError(e) {
  const err = toGatewayError(e);
  return err.status === 400 && err.code !== "context_length_exceeded" || /model param|invalid model|variant|max ?mode/i.test(errorMessage(e));
}

async function handleCompletion(req, res) {
  const auth = requireAuth();
  const authKey = sha(auth.apiKey);
  const sink = req.protocol === "chat" ? new ChatSink(req, res) : new ResponsesSink(req, res);
  let session = null;
  sink.onClose = () => session?.dispose();
  try {
    const sdk = await getSdk();
    sweepSessions();
    const tokens = estimateTokens(req.items, req.tools);
    const cont = findContinuation(req, authKey);
    let outcome = null;

    if (cont) {
      session = cont.session;
      session.touched = Date.now();
      try {
        if (cont.results) {
          log(`resume ${req.model} with ${cont.results.size} tool result(s)`);
          session.resume(cont.results, cont.extra, req.tools);
        } else {
          log(`follow-up ${req.model}`);
          session.state = "running";
          const [selection] = await selectModels(sdk, auth.apiKey, req, Math.max(tokens, session.contextUsed));
          session.tools = req.tools;
          const changed = JSON.stringify(selection) !== JSON.stringify(session.selection);
          await session.send(req, followUpMessage(req, cont.followUp), changed ? selection : null);
        }
        outcome = await session.collect(sink);
        const err = outcome.done ? outcomeError(outcome) : null;
        if (err) throw err;
      } catch (e) {
        const failure = toGatewayError(e);
        if (sink.closed || sink.emitted || failure.status === 401 || failure.status === 429 || failure.code === "session_closed") throw e;
        log(`continuation failed, starting over: ${errorMessage(e)}`);
        session.dispose();
        session = null;
        outcome = null;
      }
    }

    if (!outcome) {
      const selections = await selectModels(sdk, auth.apiKey, req, tokens);
      for (let i = 0; i < selections.length; i++) {
        if (sink.closed) throw new GatewayError(499, "Client disconnected", "cancelled");
        session = new Session(sdk, req, authKey);
        try {
          log(`start ${JSON.stringify(selections[i])} tools=${req.tools.size}`);
          await session.create(auth.apiKey, selections[i], req);
          if (sink.closed) { session.agent.close(); throw new GatewayError(499, "Client disconnected", "cancelled"); }
          await session.send(req, coldMessage(req));
          outcome = await session.collect(sink);
          const err = outcome.done ? outcomeError(outcome) : null;
          if (err) throw err;
          break;
        } catch (e) {
          if (i + 1 < selections.length && !sink.emitted && !sink.closed && isSelectionError(e)) {
            log(`retrying without model options: ${errorMessage(e)}`);
            session.dispose();
            continue;
          }
          throw unavailableModelError(toGatewayError(e), req.model);
        }
      }
    }

    session.history = req.items.map(itemKey);
    session.touched = Date.now();
    if (outcome.done) {
      let reply = outcome.text;
      if (session.schema && outcome.result?.structuredOutput !== undefined) {
        reply = JSON.stringify(outcome.result.structuredOutput);
        sink.text(reply);
      } else if (session.schema && reply) {
        sink.text(reply);
      } else if (!session.sawText && str(outcome.result?.result)) {
        reply = outcome.result.result;
        sink.text(reply);
      }
      session.reply = reply;
      session.state = "idle";
      if (!reply.trim()) session.dispose();
    } else {
      for (const call of outcome.calls) {
        session.outstanding.set(call.callId, call);
        sink.call(call);
      }
      session.state = "parked";
    }
    sink.finish(usageFor(session, req, sink.outputChars));
  } catch (e) {
    session?.dispose();
    const err = toGatewayError(e);
    if (err.status !== 499) log(`error ${err.status}: ${err.message}`);
    sink.fail(err);
  }
}

// ---------------------------------------------------------------------------
// HTTP server

function sendJson(res, status, body) {
  const data = Buffer.from(JSON.stringify(body));
  res.writeHead(status, { "Content-Type": "application/json", "Content-Length": data.length, Connection: "close" });
  res.end(data);
}

function authorized(req) {
  const given = Buffer.from(str(req.headers.authorization));
  const expected = Buffer.from(`Bearer ${token}`);
  return given.length === expected.length && timingSafeEqual(given, expected);
}

async function readBody(req) {
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > MAX_BODY_BYTES) throw new GatewayError(413, "The request is too large.", "request_too_large");
    chunks.push(chunk);
  }
  if (!size) return {};
  try {
    return JSON.parse(Buffer.concat(chunks).toString("utf8"));
  } catch {
    throw new GatewayError(400, "The request body is not valid JSON.", "invalid_request_error");
  }
}

async function route(req, res) {
  if (!authorized(req)) return sendJson(res, 401, errorBody(new GatewayError(401, "Unauthorized", "unauthorized")));
  // Matched literally: hosts forward client paths with this token, so a path
  // like /v1/../control/logout must not resolve to a control route.
  const pathname = str(req.url).split("?")[0].replace(/^\/api(?=\/v1\/)/, "").replace(/\/+$/, "");
  const method = req.method;
  if (method === "POST" && pathname === "/control/login") {
    // Answer before the host gives up; the host keeps polling while installing.
    await Promise.race([startLogin(), sleep(20000)]);
    return sendJson(res, 200, loginStatus());
  }
  if (method === "GET" && pathname === "/control/login") return sendJson(res, 200, loginStatus());
  if (method === "POST" && pathname === "/control/login/cancel") {
    cancelLogin();
    return sendJson(res, 200, loginStatus());
  }
  if (method === "GET" && pathname === "/control/usage") return sendJson(res, 200, { windows: await readUsage() });
  if (method === "POST" && pathname === "/v1/responses") return handleCompletion(parseRequest(await readBody(req), "responses"), res);
  if (method === "POST" && pathname === "/v1/chat/completions") return handleCompletion(parseRequest(await readBody(req), "chat"), res);
  return sendJson(res, 404, errorBody(new GatewayError(404, `The Grok Build connection does not support ${method} ${pathname}.`, "not_found")));
}

function main() {
  if (!token) {
    console.error("DROIDPROXY_GATEWAY_TOKEN is required");
    process.exit(2);
  }
  fs.mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  fs.rmSync(storeDir, { recursive: true, force: true });
  fs.mkdirSync(workDir, { recursive: true, mode: 0o700 });
  fs.mkdirSync(storeDir, { recursive: true, mode: 0o700 });
  try { if (fs.statSync(logFile).size > 2 * 1024 * 1024) fs.rmSync(logFile); } catch {}

  process.on("unhandledRejection", (e) => log(`unhandled: ${errorMessage(e)}`));
  process.on("uncaughtException", (e) => log(`uncaught: ${e?.stack || e}`));

  const server = http.createServer((req, res) => {
    route(req, res).catch((e) => {
      const err = toGatewayError(e);
      log(`error ${err.status}: ${err.message}`);
      if (!res.headersSent) sendJson(res, err.status, errorBody(err));
      else res.end();
    });
  });
  server.requestTimeout = 0;
  server.headersTimeout = 60000;

  const shutdown = () => {
    cancelLogin();
    try {
      if (JSON.parse(fs.readFileSync(infoFile, "utf8")).pid === process.pid) fs.rmSync(infoFile, { force: true });
    } catch {}
    resetSessions();
    setTimeout(() => process.exit(0), 200);
  };
  process.on("SIGTERM", shutdown);
  process.on("SIGINT", shutdown);
  if (parentPid > 0) {
    setInterval(() => {
      try { process.kill(parentPid, 0); } catch (e) { if (e.code === "ESRCH") shutdown(); }
    }, 2000).unref();
  }
  setInterval(sweepSessions, 60000).unref();

  server.listen(Number(process.env.DROIDPROXY_GATEWAY_PORT || 0), "127.0.0.1", () => {
    writePrivate(infoFile, { port: server.address().port, pid: process.pid });
    log(`listening on ${server.address().port}`);
    if (readAuth()) getSdk().catch((e) => log(errorMessage(e)));
  });
}

main();
