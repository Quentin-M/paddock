// Written by paddock at every launch; edits are lost.
// Guard: rules that run in code. Bash file reads go through `read`, test and build output is
// reduced, test-runner subagents get a narrow brief. Every decision and its outcome is appended to
// the session transcript for `paddock cost`. A `!` handoff to Q is sent back to the agent to run with
// pty, a `!` run that fails (or that the agent asked for) starts a turn, and a bash command that
// times out 3 times in a row is blocked until Q writes again. Also: an agent that waits or stops while
// a job runs is sent back once to independent work, a push or a "tests pass" claim after unchecked
// edits or a failed check is questioned once, the main agent answers advisor blockers, single-target
// gradlew tests go to fast-test.sh, configured prod kubectl contexts stay read-only, and a changed
// AGENTS.md is announced mid-session.
// @ts-nocheck

import { execFile } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { mkdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { isAbsolute, join, relative, resolve } from "node:path";
import { promisify } from "node:util";
import { GUARD_HOOKS, bindHooks, commandRunner, createGuardState, programOf, shellSegments } from "./paddock-reload.ts";

const REFETCH_WINDOW_TURNS = 10;
const REDUCE_MIN_BYTES = 4096;
const MIN_REDUCED_BYTES = 64;
const REDUCE_MAX_LINES = 150;
const REDUCE_MAX_NAMES = 400;
const REDUCE_MAX_LINE = 500;
const BRIEF =
  "Run exactly the command(s) below. Return counts, failing test names and their assertion lines. Do not read source, edit files or diagnose.";
const TIMEOUT_STRIKES = 3;
const BANG_POLL_MS = 200;
const BANG_WATCH_MS = 2 * 60 * 60 * 1000;
const HANDOFF = /`!!? +([^`\n]+?)\s*`|^!!? +(\S.*)$/gm;
const BACKGROUNDED = /^\[backgrounded as ([^\s,]+)/m;
const RUN_IT =
  "You handed Q a `!` command. Run it yourself with the bash tool and `pty: true`: Q types any password, MFA code or prompt answer in the overlay, and the result comes back to you. Keep the handoff only when pty cannot do it (a GUI click, a terminal outside omp), and say why in one line. If you only mentioned a `!` command without asking Q to run it, reply with nothing.";

const strikeNote = (command, n) =>
  `[paddock: \`${command}\` timed out ${n} times in a row. Stop retrying it: it is likely waiting on a browser, a prompt or a login nobody is answering. Tell Q what it needs and move on to other work. Reruns stay blocked until Q writes again.]`;

const pace = (ids) =>
  `[paddock: ${ids.join(", ")} still running, and its result will wake you. Meanwhile, do the work that does not need it: follow-ups you named, review comments, tests, docs, the next task. Add each to \`todo\` and start the first one now, without asking Q, when it is in scope and reversible. If nothing is left, carry on waiting and do not explain.]`;
const WAITING_JOB = /^- `([^`]+)`/gm;
const FINISHED_JOB = /^### (\S+) \[\w+\] — (completed|failed)/gm;
const EDITED_PATH = /^\[([^\]#\n]+)#[0-9A-Fa-f]{4}\]/gm;
const WRITTEN_PATH = /^\[?([^\]#]+)(?:#[0-9A-Fa-f]{4}\])?$/;
const CODE_FILE = /\.(java|kt|go|zig|rs|py|sh|sql|gradle|feature|[cm]?[jt]sx?|vue|svelte)$/;
const SHELLS = new Set(["bash", "sh", "zsh", "ssh", "python", "python3"]);
const TASK_RUNNERS = new Set("npm pnpm yarn bun npx bunx pnpx make just tox nox mvn mvnw gradle gradlew cargo go".split(" "));
const CHECKERS = new Set("gotestsum pytest py.test jest vitest mocha tsc eslint golangci-lint staticcheck".split(" "));
const CHECK_TASK = /^(\w*tests?|\w*check|vet|clippy|nextest|lint|build|verify|typecheck|compile\w*|pytest|vitest|jest|mocha|tsc|eslint)$/i;
const CHECK_SCRIPT = /(^|[-_.])(tests?|checks?|verify|lint|guards|typecheck)([-_.]|$)/i;
const FAILURE_OUTPUT = /^\s*(FAIL|--- FAIL:|FAILED|BUILD FAILED|ERROR)\b|^\s*(Tests:?\s+)?[1-9]\d* (tests? )?fail(ed|ures?)?\b(?!\s*[=:])|\b[1-9]\d* failed\b(?!\s*[=:])|\bfailed\s*[=:]\s*[1-9]|\berror TS\d+/m;
const PASS_OUTPUT = /^ok\s+\S+|\bBUILD SUCCESSFUL\b|^\s*(Tests:?\s+)?[1-9]\d* (tests? )?pass(ed|ing)?\b|\b[1-9]\d* passed\b|\btest result: ok\b|\bPASS\b/m;
const FILTERED_OUTPUT = /\|\s*(head|grep|rg)\b/;
const EVAL_PUSH = /(\bsh|\brun|Popen|check_call|check_output|\$)\s*[(`][^\n]*\bgit\b[^\n]*\bpush\b/;
const GIT_TIMEOUT_MS = 3000;
const MAX_SHELL_RUNS = 500;
const execFileAsync = promisify(execFile);
const PASS_CLAIM =
  /\b(tests?|suite|build|CI|checks?|lint|typecheck)\b[^.\n|]{0,40}\b(pass(es|ed|ing)?|green|succeed(s|ed)?)\b|\b(all|everything)\b[^.\n|]{0,20}\bgreen\b|\b\d+\/\d+ (tests? )?(pass|green)/i;
const HEDGED = /\b(once|when|until|after|if|not|isn't|still|waiting|pending|running|will|should|before|needs?)\b/i;
const ACKNOWLEDGES = /\b(blockers?|advisor|advisory|accept(s|ed|ing)?|rebut\w*|agree[sd]?|disagree\w*)\b/i;
const GRADLE_REASON = "Use `gradle/fast-test.sh <Target>` (no Gradle daemon). Pass ALLOW_GRADLE_TEST=1 if you must force Gradle.";
const GRADLE_HEAVY = /(^|:)(cucumberTest|integrationTest|build|generateSBECodec|buildAndMergeSwaggerDocs.*|installDist)$/;
const KUBECTL_READ = new Set(["get", "describe", "logs", "top", "explain", "api-resources", "api-versions", "version"]);
const KUBECTL_CONFIG_READ = new Set(["view", "get-contexts", "get-clusters", "get-users", "current-context"]);
const NESTED_SHELLS = new Set(["sh", "bash", "zsh"]);
const KUBECTL_VALUE_FLAGS = new Set(
  "--context -n --namespace --kubeconfig -o --output -l --selector --cluster --user -s --server --as --as-group --as-uid --request-timeout --token -v --v --cache-dir --certificate-authority --client-certificate --client-key --tls-server-name --profile --profile-output".split(" "),
);
const SHELL_KEYWORDS = new Set(["do", "then", "else", "elif", "if", "while", "until", "!", "{", "("]);

/** Whether one shell segment runs tests, a build or a linter: directly, as a task, through a script, or inside `bash -c` or `ssh`. */
function isCheck(words, depth = 0) {
  const [first, ...args] = programOf(words);
  if (first === undefined) return false;
  const program = first.split("/").pop();
  if (CHECKERS.has(program)) return true;
  if (TASK_RUNNERS.has(program)) return args.some((a) => a.split(":").some((task) => CHECK_TASK.test(task)));
  if (!SHELLS.has(program)) return program !== "test" && CHECK_SCRIPT.test(program);
  return args.some((a) => {
    if (/\s/.test(a)) return depth < 3 && (shellSegments(a) ?? []).some((inner) => isCheck(inner, depth + 1));
    return CHECKERS.has(a) || CHECK_SCRIPT.test(a.split("/").pop());
  });
}

function isPush(words) {
  const run = programOf(words);
  if (run[0]?.split("/").pop() !== "git") return false;
  let i = 1;
  while (run[i]?.startsWith("-")) i += run[i] === "-C" || run[i] === "-c" ? 2 : 1;
  return run[i] === "push" && !run.includes("--dry-run") && !run.includes("--delete");
}

/** A command without comments and heredoc bodies: the text in them is data, never a command or an option. */
function shellCode(command) {
  let code = "";
  let quote = "";
  const heredocs = [];
  for (let i = 0; i < command.length; i++) {
    const c = command[i];
    if (c === "\\" && quote !== "'") {
      code += c + (command[++i] ?? "");
      continue;
    }
    if (quote) {
      if (c === quote) quote = "";
    } else if (c === "'" || c === '"') {
      quote = c;
    } else if (c === "#" && (i === 0 || /[\s;|&(]/.test(command[i - 1]))) {
      while (i + 1 < command.length && command[i + 1] !== "\n") i++;
      continue;
    } else if (c === "<" && command.startsWith("<<<", i)) {
      code += "<<<";
      i += 2;
      continue;
    } else if (c === "<" && command[i + 1] === "<") {
      const opener = /^<<(-?)\s*(['"]?)([\w.-]+)\2/.exec(command.slice(i, i + 200));
      if (opener) {
        heredocs.push({ end: opener[3], indented: opener[1] === "-" });
        i += opener[0].length - 1;
        continue;
      }
    } else if (c === "\n" && heredocs.length > 0) {
      let at = i + 1;
      for (const { end, indented } of heredocs.splice(0)) {
        while (at < command.length) {
          const eol = command.indexOf("\n", at);
          const line = command.slice(at, eol < 0 ? command.length : eol);
          at = eol < 0 ? command.length : eol + 1;
          if ((indented ? line.replace(/^\t+/, "") : line) === end) break;
        }
      }
      i = at - 1;
    }
    code += c;
  }
  return code;
}

/** The segments of a command, each with the operator that follows it; quotes stay inside their segment. */
function shellSteps(command) {
  const steps = [];
  let from = 0;
  let quote = "";
  for (let i = 0; i < command.length; i++) {
    const c = command[i];
    if (c === "\\" && quote !== "'") i++;
    else if (quote) quote = c === quote ? "" : quote;
    else if (c === "'" || c === '"') quote = c;
    else if (";\n|&".includes(c)) {
      if (c === "&" && (command[i - 1] === ">" || command[i - 1] === "<" || command[i + 1] === ">")) continue;
      const op = command[i + 1] === c && (c === "|" || c === "&") ? c + c : c;
      const words = shellSegments(command.slice(from, i))?.[0];
      if (words) steps.push({ words, op });
      i += op.length - 1;
      from = i + 1;
    }
  }
  const words = shellSegments(command.slice(from))?.[0];
  if (words) steps.push({ words, op: "" });
  return steps;
}

/** `errexit` and `pipefail` after these steps' `set` commands, applied in order. */
function shellOptions(steps, options) {
  for (const { words } of steps) {
    if (words[0] !== "set") continue;
    for (let i = 1; i < words.length; i++) {
      const flags = /^([-+])(\w+)$/.exec(words[i]);
      if (!flags) break;
      const on = flags[1] === "-";
      if (flags[2].includes("e")) options.errexit = on;
      if (flags[2].includes("o") && words[i + 1] in options) options[words[i + 1]] = on;
      if (flags[2].includes("o")) i++;
    }
  }
  return options;
}

/**
 * Whether a check in these steps can fail while the shell still reaches the last step or exits 0.
 * omp's own shell sets pipefail; a nested one does not. `set -e` ignores a failure that `&&` follows.
 */
function hidesExit(steps, depth = 0) {
  const hides = (step, i) => {
    if (!isCheck(step.words)) return false;
    if (depth < 3 && step.words.some((word) => /\s/.test(word) && hidesExit(shellSteps(word), depth + 1))) return true;
    const { errexit, pipefail } = shellOptions(steps.slice(0, i), { errexit: false, pipefail: depth === 0 });
    let exits = errexit;
    for (let j = i; j < steps.length - 1; j++) {
      const { op } = steps[j];
      const [next, status] = steps[j + 1].words;
      if (op === "&" || (op === "|" && !pipefail)) return true;
      if (op === "&&") exits = false;
      if (op === "||") {
        if (next === "exit" || next === "return") return status === "0";
        if (next !== "false") return true;
        exits = errexit;
      }
      if (op === ";" || op === "\n") return !exits;
    }
    return steps[steps.length - 1].op === "&";
  };
  return steps.some(hides);
}

/** Whether the command runs checks before its push, and a failure of any of them stops the push. */
function checksBeforePush(command) {
  const steps = shellSteps(command);
  const pushes = steps.filter(({ words }) => isPush(words));
  if (pushes.length !== 1) return false;
  const before = steps.slice(0, steps.indexOf(pushes[0]) + 1);
  if (!before.some(({ words }) => isCheck(words))) return false;
  return !hidesExit([...before.slice(0, -1), { ...before[before.length - 1], op: "" }]);
}

/** The directory the push at `segments[at]` runs in, following `cd`, `git -C` and plain assignments; null when it cannot be read off the command. */
function pushDir(segments, at, cwd) {
  const vars = new Map([["HOME", homedir()]]);
  let dir = cwd;
  const go = (path) => {
    const expanded = path.replace(/^~(?=\/|$)/, homedir()).replace(/\$\{?(\w+)\}?/g, (all, name) => vars.get(name) ?? all);
    dir = dir === null || expanded.includes("$") ? null : resolve(dir, expanded);
  };
  for (const words of segments.slice(0, at)) {
    for (const word of words) {
      const assigned = /^([A-Za-z_]\w*)=(.*)$/.exec(word);
      if (assigned) vars.set(assigned[1], assigned[2]);
    }
    const move = programOf(words);
    if (move[0] === "cd" && move[1]) go(move[1]);
  }
  const push = programOf(segments[at]);
  for (let i = 1; i < push.length && push[i] !== "push"; i++) if (push[i] === "-C") go(push[++i]);
  return dir;
}

/** Code files the branch or worktree at `dir` changes against its upstream, with their mtimes; none outside a repo with a remote. */
async function branchFiles(dir) {
  const git = async (...args) => (await execFileAsync("git", ["-C", dir, ...args], { timeout: GIT_TIMEOUT_MS, maxBuffer: 1 << 24 })).stdout;
  let top;
  try {
    top = (await git("rev-parse", "--show-toplevel")).trim();
  } catch {
    return [];
  }
  for (const ref of ["@{upstream}", "origin/HEAD", "origin/main", "origin/master"]) {
    let base;
    try {
      base = (await git("merge-base", ref, "HEAD")).trim();
    } catch {
      continue;
    }
    const changed = await git("diff", "--name-only", "--no-renames", "--diff-filter=d", "-z", base);
    const untracked = await git("ls-files", "--others", "--exclude-standard", "--full-name", "-z", ":/");
    return `${changed}${untracked}`.split("\0").filter((path) => CODE_FILE.test(path)).flatMap((path) => {
      const st = statSync(join(top, path), { throwIfNoEntry: false });
      return st ? [{ path: join(top, path), mtime: st.mtimeMs }] : [];
    });
  }
  return [];
}

function finalText(message) {
  if (message?.role !== "assistant" || !Array.isArray(message.content)) return null;
  if (message.stopReason === "aborted" || message.stopReason === "error") return null;
  if (message.content.some((c) => c?.type === "toolCall")) return null;
  return message.content.filter((c) => c?.type === "text").map((c) => c.text).join("\n");
}

/** The `./gradlew` single-target test run a command is, with whether it opts out of the redirect; null otherwise. */
function gradleTest(command) {
  const tokens = tokenize(command.replace(/\s2>&1(?=\s|$)/g, ""))?.map((t) => t.text);
  if (!tokens) return null;
  let i = 0;
  while (/^[A-Za-z_]\w*=/.test(tokens[i] ?? "")) i++;
  if (tokens[i] !== "./gradlew") return null;
  const args = tokens.slice(i + 1);
  let targets = 0;
  let tasks = 0;
  for (let j = 0; j < args.length; j++) {
    if (GRADLE_HEAVY.test(args[j])) return null;
    if (args[j] === "--tests") {
      targets++;
      j++;
    } else if (args[j].startsWith("--tests=")) targets++;
    else if (/(^|:)test$/.test(args[j])) tasks++;
  }
  return targets === 1 && tasks === 1 ? { forced: tokens.slice(0, i).includes("ALLOW_GRADLE_TEST=1") } : null;
}

function kubectlVerb(args) {
  let verb;
  let subverb;
  let context;
  let kubeconfig;
  for (let i = 0; i < args.length && args[i] !== "--"; i++) {
    const arg = args[i];
    if (arg.startsWith("-")) {
      const eq = arg.indexOf("=");
      const flag = eq < 0 ? arg : arg.slice(0, eq);
      const value = eq >= 0 ? arg.slice(eq + 1) : KUBECTL_VALUE_FLAGS.has(flag) ? args[++i] : undefined;
      if (flag === "--context") context = value;
      else if (flag === "--kubeconfig") kubeconfig = value;
    } else if (verb === undefined) {
      verb = arg.replace(/\)+$/, "");
    } else if (subverb === undefined) {
      subverb = arg.replace(/\)+$/, "");
    }
  }
  return { verb, subverb, context, kubeconfig };
}

function readLocalKubectlPolicy(config) {
  if (config.kubectlReadOnly === false) return null;
  if (config.kubectlReadOnly && typeof config.kubectlReadOnly === "object") return config.kubectlReadOnly;
  try {
    const raw = readFileSync(join(process.env.HOME || homedir(), ".paddock", "guard.local.json"), "utf8");
    const parsed = JSON.parse(raw);
    return parsed?.kubectlReadOnly && typeof parsed.kubectlReadOnly === "object" ? parsed.kubectlReadOnly : null;
  } catch {
    return null;
  }
}

/** The first mutating kubectl verb a command runs against a read-only context, explicitly or through an unpinned context. */
function readOnlyKubectlMutation(command, env, policy, depth = 0) {
  if (depth > 3 || !policy?.contexts?.length) return null;
  const contexts = new Set(policy.contexts);
  const safeSuffix = policy.safeKubeconfigSuffix;
  let exported = env;
  for (const words of shellSegments(command) ?? []) {
    if (words[0] === "export") {
      exported = words.find((w) => w.startsWith("KUBECONFIG="))?.slice(11) ?? exported;
      continue;
    }
    let start = 0;
    while (SHELL_KEYWORDS.has(words[start])) start++;
    const segment = words.slice(start).map((w, i) => (i === 0 ? w.replace(/^[$(`]+/, "") : w));
    let run = programOf(segment);
    const inline = segment.slice(0, segment.length - run.length).find((w) => w.startsWith("KUBECONFIG="))?.slice(11);
    const bin = run[0]?.split("/").pop();
    if (bin && NESTED_SHELLS.has(bin)) {
      const ci = run.findIndex((w, i) => i > 0 && (w === "-c" || /^-[a-z]*c[a-z]*$/.test(w)));
      if (ci >= 0 && run[ci + 1]) {
        const inner = readOnlyKubectlMutation(run[ci + 1], inline ?? exported, policy, depth + 1);
        if (inner) return inner;
      }
      continue;
    }
    if (run[0] === "sudo" || run[0] === "xargs") run = run.slice(run.findIndex((w) => w.split("/").pop() === "kubectl"));
    if (run[0]?.split("/").pop() !== "kubectl") continue;
    const { verb, subverb, context, kubeconfig } = kubectlVerb(run.slice(1));
    if (!verb || KUBECTL_READ.has(verb)) continue;
    if (verb === "config" && subverb && KUBECTL_CONFIG_READ.has(subverb)) continue;
    const cfg = kubeconfig ?? inline ?? exported;
    const hitsUnpinned = context === undefined && safeSuffix && !cfg?.endsWith(safeSuffix);
    if ((context && contexts.has(context)) || hitsUnpinned) {
      return { verb: verb === "config" && subverb ? `config ${subverb}` : verb, context: context ?? policy.contexts[0] };
    }
  }
  return null;
}

function agentsHashes(cwd) {
  const paths = [join(cwd, "AGENTS.md"), join(process.env.HOME || homedir(), ".omp", "agent", "AGENTS.md")];
  return new Map(
    paths.map((path) => {
      try {
        return [path, createHash("sha256").update(readFileSync(path)).digest("hex")];
      } catch {
        return [path, null];
      }
    }),
  );
}

/** The `!` commands a final assistant message (one with no tool calls) hands to Q. */
function handoffsIn(message) {
  if (message?.role !== "assistant" || !Array.isArray(message.content)) return [];
  if (message.content.some((c) => c?.type === "toolCall")) return [];
  const text = message.content.filter((c) => c?.type === "text").map((c) => c.text).join("\n");
  return [...text.matchAll(HANDOFF)].map((m) => (m[1] ?? m[2]).trim());
}

const bytes = (text) => Buffer.byteLength(text, "utf8");

function tokenize(command) {
  const tokens = [];
  let word = "";
  let started = false;
  let glob = false;
  const push = () => {
    if (started) tokens.push({ text: word, glob });
    word = "";
    started = false;
    glob = false;
  };
  for (let i = 0; i < command.length; i++) {
    const c = command[i];
    if (c === "'") {
      const end = command.indexOf("'", i + 1);
      if (end < 0) return null;
      word += command.slice(i + 1, end);
      started = true;
      i = end;
    } else if (c === '"') {
      started = true;
      let j = i + 1;
      for (; j < command.length && command[j] !== '"'; j++) {
        if (command[j] === "$" || command[j] === "`") return null;
        if (command[j] === "\\") {
          j++;
          if (j >= command.length) return null;
          if (!'"\\$`'.includes(command[j])) word += "\\";
        }
        word += command[j];
      }
      if (j >= command.length) return null;
      i = j;
    } else if (c === "\\") {
      if (i + 1 >= command.length || command[i + 1] === "\n") return null;
      word += command[++i];
      started = true;
    } else if (c === " " || c === "\t") {
      push();
    } else if ("|&;<>(){}$`!\n#".includes(c)) {
      return null;
    } else if (c === "~" && !started) {
      return null;
    } else {
      if ("*?[".includes(c)) glob = true;
      word += c;
      started = true;
    }
  }
  push();
  return tokens;
}

function readableFile(token, cwd) {
  if (token.glob || token.text === "" || token.text.startsWith("-")) return false;
  const abs = resolve(cwd, token.text);
  const rel = relative(cwd, abs);
  if (rel === "" || rel.startsWith("..") || isAbsolute(rel)) return false;
  try {
    return statSync(abs).isFile();
  } catch {
    return false;
  }
}

/** The omp `read` call that replaces a bash command reading worktree files, or null when the command is anything else. */
function replacementRead(command, cwd) {
  const tokens = tokenize(command);
  if (!tokens || tokens.length < 2) return null;
  const [name, ...args] = tokens.map((t) => t.text);
  const files = (list) => (list.length > 0 && list.every((t) => readableFile(t, cwd)) ? list.map((t) => t.text) : null);
  const one = (file, selector) => {
    const path = files([file]);
    return path ? [`read ${path[0]}${selector}`] : null;
  };
  let reads = null;
  if (name === "cat") {
    const rest = tokens.slice(1).filter((t) => t.text !== "-n");
    const paths = files(rest);
    reads = paths ? paths.map((p) => `read ${p}`) : null;
  } else if (name === "nl") {
    reads = args.length === 1 ? one(tokens[1], "") : null;
  } else if (name === "sed") {
    const m = args.length === 3 && args[0] === "-n" ? /^(\d+)(?:,(\d+))?p$/.exec(args[1]) : null;
    if (m) {
      const from = Number(m[1]);
      const to = m[2] === undefined ? from : Number(m[2]);
      if (from >= 1 && to >= from) reads = one(tokens[3], from === to ? `:${from}` : `:${from}-${to}`);
    }
  } else if (name === "head" || name === "tail") {
    let count;
    if (args.length === 3 && args[0] === "-n" && /^\d+$/.test(args[1])) count = Number(args[1]);
    else if (args.length === 2 && /^-n\d+$/.test(args[0])) count = Number(args[0].slice(2));
    if (count >= 1) reads = one(tokens[tokens.length - 1], name === "head" ? `:1-${count}` : `:-${count}`);
  }
  return reads ? reads.join(", ") : null;
}

const GO_FAIL = { re: /^\s*--- FAIL: /, after: 12, cont: /^\s+\S/ };
const PROFILES = {
  go: {
    shape: /^(ok|FAIL)\s+\S+\s+(\d|\(cached\))|^\s*--- FAIL: /m,
    summary: /^(FAIL\b|exit status \d+|# \S+|\S+\.go:\d+:\d+: )/,
    names: [GO_FAIL, { re: /^panic: /, after: 8, cont: /\S/ }],
    evidence: /^\s+(\S+\.go:\d+(:\d+)?: |Error Trace:|Error:|Messages:|expected:|actual\s*:)/,
  },
  pytest: {
    shape: /^={3,} (test session starts|FAILURES|short test summary)/m,
    summary: /^(={3,} (?!test session starts).* ={3,}$|(FAILED|ERROR) \S+)/,
    names: [{ re: /^_{3,} .+ _{3,}$/, after: 0 }],
    evidence: /^(E\s|\S+\.py:\d+: )/,
  },
  js: {
    shape: /^\s*(Tests:|Test Suites:|Test Files\s)|^\(fail\) |^bun test v/m,
    summary: /^\s*(Tests?:|Test Suites:|Test Files\s|Snapshots:|Time:|Duration|Ran \d+ tests|\d+ (pass|fail|passing|failing|skipped)\b|Tests\s+\d)/,
    names: [{ re: /^\s*(●|\(fail\)|FAIL\s|✕|×|✗)/, after: 0 }],
    evidence: /^\s*(expect\(|Expected|Received|- Expected|\+ Received|AssertionError|\w*Error:|error:|>\s*\d+ \||at .*\.(test|spec)\.\w+:\d+)/,
  },
  cargo: {
    shape: /^test result: /m,
    summary: /^(test result:|error(\[E\d+\])?: |\s+--> )/,
    names: [
      { re: /^test .* \.\.\. FAILED$/, after: 0 },
      { re: /^---- .* stdout ----$/, after: 10, cont: /\S/ },
      { re: /^failures:$/, after: 30, cont: /^\s+\S/ },
    ],
    evidence: /^\s*(thread '.*' panicked at|assertion|left:|right:)/,
  },
  mvn: {
    shape: /^\[INFO\] BUILD /m,
    summary: /^(\[ERROR\] |\[INFO\] (BUILD|Results:|Reactor Summary)|BUILD |.*Tests run:.*Skipped: \d+$)/,
    names: [],
    evidence: /(?!)/,
  },
  gradle: {
    shape: /^BUILD (SUCCESSFUL|FAILED)/m,
    summary: /^(BUILD (SUCCESSFUL|FAILED)|\d+ tests? completed|FAILURE: |> Task \S+ FAILED|Execution failed for task)/,
    names: [
      { re: /^\S.* > .* FAILED$/, after: 6, cont: /^\s+\S/ },
      { re: /^\* What went wrong:/, after: 3, cont: /\S/ },
    ],
    evidence: /(?!)/,
  },
};

function runnerOf(command, text) {
  const runner = commandRunner(command);
  if (runner !== "wrapper") return runner;
  for (const [name, p] of Object.entries(PROFILES)) if (p.shape.test(text)) return name;
  return null;
}

/** The summary, failing names and bounded assertion lines of a test or build log; `recognized` counts the summary and failure-name lines among them. */
function reduceLog(runner, text) {
  const profile = PROFILES[runner];
  const lines = text.split("\n");
  const kept = [];
  let window = null;
  let remaining = 0;
  let evidenceKept = 0;
  let extra = 0;
  let recognized = 0;
  for (const line of lines) {
    const clipped = line.length > REDUCE_MAX_LINE ? `${line.slice(0, REDUCE_MAX_LINE)}…` : line;
    const named = profile.names.find((n) => n.re.test(line));
    if (named) {
      window = named;
      remaining = named.after;
      evidenceKept = 0;
      recognized++;
      if (kept.length < REDUCE_MAX_NAMES) kept.push(clipped);
    } else if (profile.summary.test(line)) {
      window = null;
      recognized++;
      if (kept.length < REDUCE_MAX_NAMES) kept.push(clipped);
    } else if (window && remaining > 0 && window.cont.test(line)) {
      remaining--;
      if (extra < REDUCE_MAX_LINES) {
        kept.push(clipped);
        extra++;
      }
    } else {
      window = null;
      if (profile.evidence.test(line) && evidenceKept < 12 && extra < REDUCE_MAX_LINES) {
        evidenceKept++;
        extra++;
        kept.push(clipped);
      }
    }
  }
  return { body: kept.join("\n"), dropped: lines.length - kept.length, recognized };
}

function textOf(content) {
  if (!Array.isArray(content) || content.length === 0 || content.some((c) => c?.type !== "text")) return null;
  return content.map((c) => c.text).join("");
}

function callSummary(event) {
  const input = event.input ?? {};
  if (typeof input.command === "string") return input.command;
  if (typeof input.path === "string") return input.path;
  if (typeof input.pattern === "string") return input.pattern;
  return event.toolName;
}

export function create(pi, config, state = createGuardState()) {
  state.pacedJobs ??= new Set();
  state.worked ??= true;
  state.edits ??= new Map();
  state.editSeq ??= 0;
  state.failedCheck ??= null;
  state.checkJobs ??= new Map();
  state.pushHeld ??= false;
  state.hiddenCheck ??= null;
  state.provenAt ??= Date.now();
  state.heldAt ??= 0;
  state.callStarts ??= new Map();
  state.shellRuns ??= [];
  state.claimedAt ??= 0;
  state.proven ??= new Set();
  state.blockers ??= [];
  state.blockerSeq ??= 0;
  const { watches, pendingBlocks, warned, timeouts, handoffs } = state;

  const failOpen = (hook) => (handler) => async (event, ctx) => {
    try {
      return await handler(event, ctx);
    } catch (err) {
      if (!warned.has(hook)) {
        warned.add(hook);
        console.error(`paddock-guard: ${hook} failed, continuing without it: ${err?.message ?? err}`);
      }
    }
  };

  const identity = (ctx) => {
    const agent = ctx.agent;
    return { kind: agent?.kind ?? "main", id: agent?.id ?? "", name: agent?.kind === "sub" ? agent.name : "main" };
  };

  function decision(ctx, kind, section, variant, input, action, links) {
    const id = randomBytes(8).toString("hex");
    const entry = { v: 1, id, kind, intervention: section.intervention, version: section.version, variant, agent: identity(ctx), input, action };
    if (links && Object.keys(links).length > 0) entry.links = links;
    pi.appendEntry("paddock.decision", entry);
    return id;
  }

  const outcome = (decisionId, kind, signals) => pi.appendEntry("paddock.outcome", { v: 1, decision: decisionId, kind, signals });

  function watch(decisionId, kind, files) {
    watches.push({ decisionId, kind, files, turn: state.turn });
  }

  function settleWatches(final) {
    for (let i = watches.length - 1; i >= 0; i--) {
      if (final || state.turn - watches[i].turn > REFETCH_WINDOW_TURNS) {
        const [w] = watches.splice(i, 1);
        outcome(w.decisionId, w.kind, { refetch: false });
      }
    }
  }

  const verbatim = (pointer) => (pointer.startsWith("local://") ? `${pointer}:raw` : pointer);

  const targets = (path, file) => path === file || (path.startsWith(file) && path[file.length] === ":");

  /**
   * Where the whole output of a result lives and how big it was. The `[raw output: ...]` footer names the stream's own
   * spill; `details.meta.truncation` can name a second spill omp made of the already-capped text, so it ranks below the footer.
   */
  async function locateOutput(ctx, event, text) {
    const truncation = event.details?.meta?.truncation;
    const id =
      /\[raw output: local:\/\/(\d+)\.log(?::raw)?\]/.exec(text)?.[1] ??
      truncation?.artifactId ??
      /Read local:\/\/(\d+)\.log for full output/.exec(text)?.[1];
    if (id === undefined) return { size: bytes(text), raw: text, id: undefined, pointer: undefined, files: [] };
    const pointer = `local://${id}.log`;
    const real = await ctx.sessionManager.getArtifactPath?.(String(id));
    let raw = null;
    if (real) {
      try {
        raw = readFileSync(real, "utf8");
      } catch {}
    }
    const reported = String(truncation?.artifactId) === String(id) ? truncation.totalBytes : undefined;
    const size = reported ?? (raw === null ? bytes(text) : bytes(raw));
    return { size, raw, id: String(id), pointer, files: real ? [pointer, real] : [pointer] };
  }

  async function spillOutput(ctx, located, text) {
    if (located.pointer) return located;
    const manager = ctx.sessionManager;
    const id = await manager.saveArtifact?.(text);
    if (id !== undefined) {
      const real = await manager.getArtifactPath?.(id);
      const pointer = `local://${id}.log`;
      return { ...located, id, pointer, files: real ? [pointer, real] : [pointer] };
    }
    const session = manager.getSessionId?.() ?? "session";
    const dir = join(tmpdir(), "paddock-guard", String(session));
    mkdirSync(dir, { recursive: true });
    const file = join(dir, `${Date.now()}-${state.spills++}.log`);
    writeFileSync(file, text);
    return { ...located, pointer: file, files: [file] };
  }

  async function reduceResult(event, ctx, text) {
    const section = config.reduce;
    if (!section?.enabled || event.toolName !== "bash") return null;
    const command = String(event.input?.command ?? "");
    const runner = runnerOf(command, text);
    if (!runner) return null;
    const located = await locateOutput(ctx, event, text);
    const bytesIn = located.size;
    if (bytesIn <= REDUCE_MIN_BYTES) return null;
    const reduced = reduceLog(runner, located.raw ?? text);
    const bytesOut = bytes(reduced.body);
    const skip = reduced.recognized < 1
      ? "no summary or failure lines recognised"
      : bytesOut < MIN_REDUCED_BYTES && bytesIn > 1024
        ? `reduction of ${bytesOut} bytes is too small`
        : bytesOut >= bytesIn * 0.9
          ? "reduction saves under 10%"
          : null;
    if (skip) {
      decision(
        ctx,
        "guard.reduce",
        section,
        "skip",
        { tool: "bash", command, runner, bytes: bytesIn },
        { reduced: false, reason: skip, bytes_in: bytesIn, bytes_out: bytesOut },
        { tool_call_id: event.toolCallId },
      );
      return null;
    }
    const log = await spillOutput(ctx, located, text);
    const id = decision(
      ctx,
      "guard.reduce",
      section,
      "reduce",
      { tool: "bash", command, runner, bytes: bytesIn },
      { bytes_in: bytesIn, bytes_out: bytesOut, lines_dropped: reduced.dropped, log: log.pointer },
      { tool_call_id: event.toolCallId },
    );
    watch(id, "guard.reduce", log.files);
    const footer = `[paddock reduced ${runner} output ${bytesIn} → ${bytesOut} bytes, ${reduced.dropped} lines dropped. Full log: ${verbatim(log.pointer)}]`;
    return [{ type: "text", text: `${reduced.body}\n${footer}` }];
  }

  function briefTask(event, ctx) {
    const section = config.brief;
    const input = event.input ?? {};
    const listed = new Set((section?.agents ?? []).map((a) => String(a).toLowerCase()));
    if (listed.size === 0) return null;
    const targeted = (item) => listed.has(String(item?.agent ?? "task").toLowerCase());
    const brief = (item) => ({ ...item, task: `${BRIEF}\n\n${item.task}` });
    const fresh = (item) => targeted(item) && typeof item.task === "string" && !item.task.startsWith(BRIEF);
    let revised;
    const indexes = [];
    if (Array.isArray(input.tasks)) {
      const tasks = input.tasks.map((item, i) => {
        if (!fresh(item)) return item;
        indexes.push(i);
        return brief(item);
      });
      revised = { ...input, tasks };
    } else if (fresh(input)) {
      indexes.push(0);
      revised = brief(input);
    }
    if (indexes.length === 0) return null;
    decision(
      ctx,
      "guard.brief",
      section,
      "brief",
      { tool: "task", agents: [...listed], items: indexes.length },
      { template: BRIEF, item_indexes: indexes },
      { tool_call_id: event.toolCallId },
    );
    return { input: revised };
  }

  function blockRead(event, ctx) {
    const section = config.block;
    if (!section?.enabled || typeof event.input?.command !== "string") return null;
    const replacement = replacementRead(event.input.command, ctx.cwd);
    if (!replacement) return null;
    const reason = `Use the read tool, not bash: ${replacement}`;
    const id = decision(
      ctx,
      "guard.block",
      section,
      "block",
      { tool: "bash", command: event.input.command },
      { blocked: true, reason, replacement },
      { tool_call_id: event.toolCallId },
    );
    pendingBlocks.push({ id, toolCallId: event.toolCallId });
    return { block: true, reason };
  }

  const isMain = (ctx) => identity(ctx).kind === "main";

  function refuse(ctx, kind, input, reason, links) {
    decision(ctx, kind, { intervention: `${kind}/1`, version: config.block?.version }, "block", input, { blocked: true, reason }, links);
    return { block: true, reason };
  }

  /** Refuses once for every pending blocker and settles them, so the gate can never deadlock. */
  function settleBlockers(ctx, tool, links) {
    const ids = state.blockers.splice(0);
    const reason = `Advisor blocker ${ids.join(", ")} is unanswered. Reply with one visible line accepting or rebutting it, then carry on.`;
    return refuse(ctx, "guard.blocker_ack", { tool, blockers: ids }, reason, links);
  }

  function guardWait(event, ctx) {
    if (!isMain(ctx) || config.blockerAck === false || state.blockers.length === 0) return null;
    return settleBlockers(ctx, "wait", { tool_call_id: event.toolCallId });
  }

  /** The keep-working note for running jobs this session has not been told about yet; each job is noted once. */
  function paceJobs(ctx, ids, at) {
    if (config.keepWorking === false) return null;
    const fresh = ids.filter((id) => !state.pacedJobs.has(id));
    if (fresh.length === 0) return null;
    for (const id of fresh) state.pacedJobs.add(id);
    const note = pace(fresh);
    decision(ctx, "guard.pace", { intervention: "guard.pace/1", version: config.block?.version }, "nudge", { at, jobs: fresh }, { note });
    return note;
  }

  /**
   * Records a check result; a pass proves only the changes made by the time that check started. Output
   * naming failures is a failure even at exit 0. A command that can hide its check's exit code needs a
   * pass in its unfiltered output, else it proves nothing.
   */
  function settleCheck(command, exitedClean, text, startedAt = state.editSeq, startedMs = Date.now()) {
    const failed = !exitedClean || FAILURE_OUTPUT.test(text ?? "");
    const filtered = FILTERED_OUTPUT.test(command) && !/fail/i.test(command);
    const hidden = !failed && hidesExit(shellSteps(command)) && (filtered || !PASS_OUTPUT.test(text ?? ""));
    state.pushHeld = false;
    state.heldAt = 0;
    state.claimedAt = 0;
    state.failedCheck = failed ? command : null;
    state.hiddenCheck = hidden ? command : null;
    if (failed) {
      for (const path of state.proven) if (!state.edits.has(path)) state.edits.set(path, startedAt);
      state.proven.clear();
    }
    if (failed || hidden) return;
    state.provenAt = startedMs;
    state.shellRuns = state.shellRuns.filter((r) => r.to > startedMs);
    for (const [path, seq] of state.edits) {
      if (seq > startedAt) continue;
      state.edits.delete(path);
      state.proven.add(path);
    }
  }

  function settleJob(id, status, text) {
    const check = state.checkJobs.get(id);
    if (check === undefined || (status !== "completed" && status !== "failed")) return;
    state.checkJobs.delete(id);
    settleCheck(check.command, status === "completed", text, check.startedAt, check.startedMs);
  }

  /** Records an edit in call order: omp announces a whole batch before running it, so a check queued behind an edit starts when the edit is done. */
  function trackEdits(event, ctx) {
    const seq = state.callStarts.get(event.toolCallId)?.seq ?? ++state.editSeq;
    state.callStarts.delete(event.toolCallId);
    if (event.isError) return;
    for (const start of state.callStarts.values()) if (start.seq >= seq) start.ms = Date.now();
    const paths = event.toolName === "write" ? [WRITTEN_PATH.exec(event.input?.path ?? "")?.[1]] : [...String(event.input?.input ?? "").matchAll(EDITED_PATH)].map((m) => m[1]);
    for (const path of paths) {
      if (typeof path !== "string" || !CODE_FILE.test(path) || /^\w+:\/\//.test(path)) continue;
      const abs = resolve(ctx.cwd, path);
      if (/^(\/private)?\/tmp\//.test(abs)) continue;
      state.edits.set(abs, seq);
      state.pushHeld = false;
      state.claimedAt = 0;
    }
  }

  function trackChecks(event, text, ctx) {
    if (event.toolName === "edit" || event.toolName === "write") {
      trackEdits(event, ctx);
    } else if (event.toolName === "wait") {
      for (const block of (text ?? "").split(/^(?=### )/m)) {
        for (const [, id, status] of block.matchAll(FINISHED_JOB)) settleJob(id, status, block);
      }
    } else if (event.toolName === "bash" || event.toolName === "eval") {
      const { ms: started, seq } = state.callStarts.get(event.toolCallId) ?? { ms: Date.now(), seq: state.editSeq };
      state.callStarts.delete(event.toolCallId);
      const command = event.toolName === "bash" ? shellCode(commandKey(event)) : "";
      const segments = shellSegments(command);
      if (segments ? segments.some((words) => isCheck(words)) : CHECK_SCRIPT.test(command)) {
        const job = text === null ? null : BACKGROUNDED.exec(text)?.[1];
        if (job) state.checkJobs.set(job, { command, startedAt: seq, startedMs: started });
        else {
          const first = segments?.find((words) => !["cd", "export", "set"].includes(programOf(words)[0]));
          settleCheck(command, !event.isError, text, seq, first && isCheck(first) ? started : Date.now());
        }
      } else {
        state.shellRuns.push({ from: started, to: Date.now() });
        if (state.shellRuns.length > MAX_SHELL_RUNS) state.shellRuns.shift();
      }
    }
  }

  /** What stands between the code and a pass, given the files changed since the last one; null when nothing does. */
  function unproven(paths) {
    if (paths.length === 0) return null;
    if (state.failedCheck !== null) return `the last check failed: \`${state.failedCheck.slice(0, 200)}\``;
    if (state.hiddenCheck !== null) {
      return `the last check could fail and still exit 0, and its output shows no pass: \`${state.hiddenCheck.slice(0, 200)}\`, so run it on its own`;
    }
    const names = paths.slice(0, 3).map((p) => p.split("/").pop());
    const more = paths.length - names.length;
    return `${names.join(", ")}${more > 0 ? ` and ${more} more` : ""} changed after the last passing check`;
  }

  async function holdPush(event, ctx) {
    if (config.proofGate === false) return null;
    const source = event.toolName === "eval" ? event.input?.code : event.input?.command;
    if (typeof source !== "string") return null;
    let dir = ctx.cwd;
    if (event.toolName === "eval") {
      if (!EVAL_PUSH.test(source)) return null;
    } else {
      const command = shellCode(source);
      const segments = shellSegments(command) ?? [];
      const at = segments.findIndex(isPush);
      if (at < 0 || checksBeforePush(command)) return null;
      dir = pushDir(segments, at, ctx.cwd);
    }
    const files = dir === null ? [] : await branchFiles(dir);
    const since = Math.max(state.provenAt, state.heldAt);
    const onDisk = files.filter((file) => file.mtime > since).map((file) => file.path);
    const why = unproven([...new Set([...(state.pushHeld ? [] : state.edits.keys()), ...onDisk])]);
    if (!why) {
      state.proven.clear();
      return null;
    }
    state.pushHeld = true;
    state.heldAt = Date.now();
    const reason = `Push held once: ${why}. Run the tests that cover it, then push; in one command, join them with \`&&\` so a failure stops the push. If it was verified another way (a subagent, a lab box), push again and say how.`;
    return refuse(ctx, "guard.push", { tool: event.toolName, command: source }, reason, { tool_call_id: event.toolCallId });
  }

  async function doubtClaim(text, ctx) {
    if (config.proofGate === false) return null;
    const claim = text.split("\n").find((line) => PASS_CLAIM.test(line) && !HEDGED.test(line))?.trim().slice(0, 200);
    if (!claim) return null;
    const files = state.shellRuns.length === 0 ? [] : await branchFiles(ctx.cwd);
    const since = Math.max(state.provenAt, state.claimedAt);
    const byShell = (file) => file.mtime > since && state.shellRuns.some((r) => file.mtime >= r.from && file.mtime <= r.to);
    const onDisk = files.filter(byShell).map((file) => file.path);
    const why = unproven([...new Set([...(state.claimedAt > 0 ? [] : state.edits.keys()), ...onDisk])]);
    if (!why) return null;
    state.claimedAt = Date.now();
    const note = `[paddock: you wrote "${claim}", but ${why}. Run the check now, or correct the claim. If another run proves it, name that run in one line.]`;
    decision(ctx, "guard.claim", { intervention: "guard.claim/1", version: config.block?.version }, "nudge", { claim }, { note });
    return note;
  }

  /** Counts advisor blockers and clears answered ones; true when it sent the agent back to answer. */
  function trackBlockers(message, ctx) {
    if (config.blockerAck === false || !isMain(ctx)) return false;
    if (message?.role === "custom" && message.customType === "advisor") {
      const items = message.details?.notes ?? message.details?.advisories;
      if (Array.isArray(items) && items.length > 0) {
        for (const note of items) {
          if (note?.severity === "blocker") state.blockers.push(`B${++state.blockerSeq}`);
        }
      } else if (typeof message.content === "string") {
        for (const _ of message.content.matchAll(/severity="blocker"/g)) {
          state.blockers.push(`B${++state.blockerSeq}`);
        }
      }
      return false;
    }
    if (message?.role !== "assistant" || !Array.isArray(message.content) || state.blockers.length === 0) return false;
    const text = message.content.filter((c) => c?.type === "text").map((c) => c.text).join("\n");
    state.blockers = ACKNOWLEDGES.test(text) ? [] : state.blockers.filter((id) => !new RegExp(`\\b${id}\\b`).test(text));
    if (state.blockers.length === 0 || message.stopReason === "aborted" || message.stopReason === "error") return false;
    if (message.content.some((c) => c?.type === "toolCall")) return false;
    const { reason } = settleBlockers(ctx, "turn_end");
    pi.sendMessage({ customType: "paddock-blocker-ack", content: reason, display: true }, { deliverAs: "followUp", triggerTurn: true });
    return true;
  }

  function redirectGradle(event, ctx) {
    const command = event.input?.command;
    if (config.gradleRedirect === false || typeof command !== "string" || !command.includes("./gradlew")) return null;
    if (state.gradleStale) {
      state.gradleStale = false;
      return null;
    }
    const run = gradleTest(command);
    if (!run || !statSync(join(ctx.cwd, "gradle/fast-test.sh"), { throwIfNoEntry: false })) return null;
    const links = { tool_call_id: event.toolCallId };
    if (run.forced || event.input.env?.ALLOW_GRADLE_TEST === "1") {
      const section = { intervention: "guard.gradle/1", version: config.block?.version };
      decision(ctx, "guard.gradle", section, "override", { tool: "bash", command }, { blocked: false }, links);
      return null;
    }
    return refuse(ctx, "guard.gradle", { tool: "bash", command }, GRADLE_REASON, links);
  }

  function guardReadOnlyKubectl(event, ctx) {
    const command = event.input?.command;
    if (typeof command !== "string" || !command.includes("kubectl")) return null;
    const policy = readLocalKubectlPolicy(config);
    if (!policy) return null;
    const hit = readOnlyKubectlMutation(command, event.input.env?.KUBECONFIG ?? process.env.KUBECONFIG, policy);
    if (!hit) return null;
    const reason = `Only read-only kubectl (${[...KUBECTL_READ].join(", ")}) is permitted on ${hit.context}; \`kubectl ${hit.verb}\` is blocked. Name another cluster with --context if you did not mean ${hit.context}.`;
    return refuse(ctx, "guard.kubectl_readonly", { tool: "bash", command, verb: hit.verb, context: hit.context }, reason, { tool_call_id: event.toolCallId });
  }

  function checkAgents(ctx) {
    if (config.agentsReload === false) return;
    const current = agentsHashes(ctx.cwd);
    const known = state.agentsHashes;
    if (!known) {
      state.agentsHashes = current;
      return;
    }
    const changed = [];
    for (const [path, hash] of current) {
      if (hash === null || hash === known.get(path)) continue;
      known.set(path, hash);
      changed.push(path);
    }
    if (changed.length === 0) return;
    pi.sendMessage(
      { customType: "paddock-agents-reload", content: `[paddock: ${changed.join(", ")} changed since you last saw it. Re-read it before going on.]`, display: true },
      { deliverAs: "aside" },
    );
  }

  function trackNextCall(event) {
    for (let i = pendingBlocks.length - 1; i >= 0; i--) {
      if (pendingBlocks[i].toolCallId === event.toolCallId) continue;
      const [b] = pendingBlocks.splice(i, 1);
      outcome(b.id, "guard.block", { next_tool: event.toolName, blocked_then: callSummary(event) });
    }
  }

  function trackRefetch(event) {
    const path = event.input?.path;
    if ((event.toolName !== "read" && event.toolName !== "grep") || typeof path !== "string") return;
    for (let i = watches.length - 1; i >= 0; i--) {
      const w = watches[i];
      if (!w.files.some((f) => targets(path, f))) continue;
      watches.splice(i, 1);
      outcome(w.decisionId, w.kind, { refetch: true, turns_after: state.turn - w.turn });
    }
  }

  const commandKey = (event) => String(event.input?.command ?? "").trim();

  function blockRetry(event) {
    const key = commandKey(event);
    const n = timeouts.get(key) ?? 0;
    return n >= TIMEOUT_STRIKES ? { block: true, reason: strikeNote(key, n) } : null;
  }

  function strike(key, timedOut) {
    if (!timedOut) {
      timeouts.delete(key);
      return 0;
    }
    const n = (timeouts.get(key) ?? 0) + 1;
    timeouts.set(key, n);
    return n;
  }

  /** Strikes for a bash result; a run omp moved to the background is counted when its job result arrives. */
  function resultStrikes(event, text) {
    const key = commandKey(event);
    if (key === "") return 0;
    const job = text === null ? null : BACKGROUNDED.exec(text)?.[1];
    if (job) {
      state.jobs.set(job, key);
      return 0;
    }
    return strike(key, event.details?.timedOut === true);
  }

  function jobStrikes(message) {
    if (message?.role !== "custom" || message.customType !== "async-result") return;
    const timedOut = typeof message.content === "string" && message.content.includes("[timed out after ");
    for (const job of message.details?.jobs ?? []) {
      const key = state.jobs.get(job.jobId);
      if (key === undefined) continue;
      state.jobs.delete(job.jobId);
      const n = strike(key, timedOut && job.status === "failed");
      if (n >= TIMEOUT_STRIKES) {
        pi.sendMessage({ customType: "paddock-strikes", content: strikeNote(key, n), display: true }, { deliverAs: "aside" });
      }
    }
  }

  function stopBang() {
    if (state.bang === null) return;
    clearInterval(state.bang);
    state.bang = null;
  }

  /** Waits for Q's `!` run to land in the transcript, then starts a turn when it failed or the agent asked for it. */
  function watchBang(event, ctx) {
    stopBang();
    const { command } = event;
    const key = command.trim();
    const since = Date.now();
    const tick = failOpen("user_bash.watch")(() => {
      if (!ctx.isIdle() || Date.now() - since > BANG_WATCH_MS) return stopBang();
      const leaf = ctx.sessionManager.getLeafEntry();
      const run = leaf?.type === "message" ? leaf.message : null;
      if (run?.role !== "bashExecution" || run.command !== command || run.timestamp < since) return;
      stopBang();
      const asked = handoffs.delete(key);
      if (run.cancelled || (run.exitCode === 0 && !asked)) return;
      const content =
        run.exitCode === 0
          ? `Q ran \`!${key}\` as you asked and it exited 0. Continue.`
          : `Q ran \`!${key}\` and it exited ${run.exitCode ?? "without a code"}. Its output is above. Find the cause, fix it, and rerun it yourself with bash \`pty: true\`.`;
      pi.sendMessage({ customType: "paddock-bang", content, display: true }, { triggerTurn: true });
    });
    state.bang = setInterval(() => void tick(), BANG_POLL_MS);
  }

  const hooks = bindHooks(GUARD_HOOKS, {
    session_start: failOpen("session_start")(async (_event, ctx) => {
      await failOpen("session_start.agents")(() => {
        state.agentsHashes = null;
        checkAgents(ctx);
      })();
      if (state.decided || identity(ctx).kind !== "main" || !process.env.PADDOCK_MAIN_DECISION) return;
      const entry = JSON.parse(process.env.PADDOCK_MAIN_DECISION);
      const valid =
        entry?.v === 1 &&
        entry.kind === "main.model" &&
        [entry.id, entry.intervention, entry.variant].every((s) => typeof s === "string" && s !== "") &&
        entry.agent && typeof entry.agent === "object" &&
        entry.input && typeof entry.input === "object" &&
        entry.action && typeof entry.action === "object";
      if (!valid) throw new Error("PADDOCK_MAIN_DECISION is not a main.model decision");
      state.decided = true;
      pi.appendEntry("paddock.decision", entry);
    }),
    turn_start: failOpen("turn_start")((_event, ctx) => {
      state.turn++;
      settleWatches(false);
      checkAgents(ctx);
    }),
    session_shutdown: failOpen("session_shutdown")(() => {
      stopBang();
      settleWatches(true);
    }),
    tool_call: async (event, ctx) => {
      await failOpen("tool_call.outcomes")(() => {
        trackNextCall(event);
        trackRefetch(event);
      })(event, ctx);
      if (event.toolName === "edit" || event.toolName === "write" || event.toolName === "task") state.worked = true;
      if (event.toolName === "edit" || event.toolName === "write") state.callStarts.set(event.toolCallId, { ms: Date.now(), seq: ++state.editSeq });
      if (event.toolName === "bash" || event.toolName === "eval") state.callStarts.set(event.toolCallId, { ms: Date.now(), seq: state.editSeq });
      if (event.toolName === "eval") return failOpen("tool_call.push")(async (e, c) => (await holdPush(e, c)) ?? undefined)(event, ctx);
      if (event.toolName === "wait") return failOpen("tool_call.wait")((e, c) => guardWait(e, c) ?? undefined)(event, ctx);
      if (event.toolName === "bash") {
        return (
          (await failOpen("tool_call.kubectl_readonly")((e, c) => guardReadOnlyKubectl(e, c) ?? undefined)(event, ctx)) ??
          (await failOpen("tool_call.gradle")((e, c) => blockRetry(e) ?? redirectGradle(e, c) ?? undefined)(event, ctx)) ??
          (await failOpen("tool_call.block")((e, c) => blockRead(e, c) ?? undefined)(event, ctx)) ??
          failOpen("tool_call.push")(async (e, c) => (await holdPush(e, c)) ?? undefined)(event, ctx)
        );
      }
      if (event.toolName === "task") return failOpen("tool_call.brief")((e, c) => briefTask(e, c) ?? undefined)(event, ctx);
    },
    tool_result: failOpen("tool_result")(async (event, ctx) => {
      const text = textOf(event.content);
      trackChecks(event, text, ctx);
      if (event.toolName === "wait" && !event.isError && text?.includes("## Still Running") && !text.includes("## Completed")) {
        const note = paceJobs(ctx, [...text.matchAll(WAITING_JOB)].map((m) => m[1]), "wait");
        if (note) return { content: [...event.content, { type: "text", text: note }] };
      }
      if (event.toolName === "bash" && String(event.input?.command ?? "").includes("gradle/fast-test.sh") && text?.includes("STALE_CLASSES")) {
        state.gradleStale = true;
      }
      const strikes = event.toolName === "bash" ? resultStrikes(event, text) : 0;
      const reduced = text === null ? null : await reduceResult(event, ctx, text);
      if (strikes >= TIMEOUT_STRIKES) {
        return { content: [...(reduced ?? event.content ?? []), { type: "text", text: strikeNote(commandKey(event), strikes) }] };
      }
      if (reduced) return { content: reduced };
    }),
    message_end: failOpen("message_end")(async (event, ctx) => {
      jobStrikes(event.message);
      if (event.message?.role === "custom" && event.message.customType === "async-result") {
        const jobs = event.message.details?.jobs ?? [];
        const report = typeof event.message.content === "string" ? event.message.content : textOf(event.message.content);
        for (const job of jobs) settleJob(job.jobId, job.status, jobs.length === 1 ? report : null);
        const content = event.message.content;
        if (typeof content === "string" && content.includes("STALE_CLASSES")) state.gradleStale = true;
      }
      if (trackBlockers(event.message, ctx) || !isMain(ctx)) return;
      const found = handoffsIn(event.message);
      for (const command of found) handoffs.add(command);
      const followUp = (customType, content) => pi.sendMessage({ customType, content, display: true }, { deliverAs: "followUp", triggerTurn: true });
      if (found.length > 0 && !state.nudged) {
        state.nudged = true;
        return followUp("paddock-run-it", RUN_IT);
      }
      const final = finalText(event.message);
      if (final === null) return;
      const doubt = await doubtClaim(final, ctx);
      if (doubt) return followUp("paddock-unproven", doubt);
      if (!state.worked) return;
      const note = paceJobs(ctx, (ctx.getAsyncJobSnapshot?.()?.running ?? []).map((job) => job.id), "turn_end");
      if (!note) return;
      state.worked = false;
      followUp("paddock-keep-working", note);
    }),
    input: failOpen("input")(() => {
      timeouts.clear();
      state.nudged = false;
      state.worked = true;
      state.claimedAt = 0;
      state.blockers = [];
    }),
    user_bash: failOpen("user_bash")((event, ctx) => {
      if (event.excludeFromContext || identity(ctx).kind !== "main" || !ctx.isIdle()) return;
      watchBang(event, ctx);
    }),
  });

  return { hooks };
}
