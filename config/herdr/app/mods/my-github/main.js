import { View, div, svg } from "gpui-kit";
import { v_flex, h_flex, ScrollHandle, Scrollbar, TextView, InputState, Input, TextareaState, Textarea } from "gpui-base";
import { spaces, panes, focused, exec, theme, window, props, checking, settings, nextCommand } from "herdr";

const CACHE_KEY = "my-github.prs.v4";
const POLL_MS = 90_000;
const MAX_PRS = 500;
const MAX_DIFF_ROWS = 1500;
const MERGEABLE_BATCH = 18;

const STORE_SYM = Symbol.for("my-github.store.v4");

const LIST_QUERY = `
query($q: String!, $cursor: String, $first: Int!) {
  viewer { login }
  search(query: $q, type: ISSUE, first: $first, after: $cursor) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on PullRequest {
        number
        title
        url
        isDraft
        updatedAt
        author { login }
        repository { nameWithOwner isArchived }
        reviewDecision
        additions
        deletions
        changedFiles
        commits(last: 1) {
          nodes {
            commit {
              statusCheckRollup { state }
            }
          }
        }
      }
    }
  }
}`;

const DETAIL_QUERY = `
query($owner: String!, $repo: String!, $number: Int!) {
  viewer { login }
  repository(owner: $owner, name: $repo) {
    mergeCommitAllowed
    squashMergeAllowed
    rebaseMergeAllowed
    pullRequest(number: $number) {
      number
      title
      url
      state
      isDraft
      body
      createdAt
      updatedAt
      baseRefName
      headRefName
      headRefOid
      additions
      deletions
      changedFiles
      mergeable
      mergeStateStatus
      reviewDecision
      author { login }
      labels(first: 10) { nodes { name color } }
      reviewRequests(first: 10) {
        nodes {
          requestedReviewer {
            ... on User { login }
            ... on Team { name }
          }
        }
      }
      commits(last: 1) {
        nodes {
          commit {
            statusCheckRollup {
              state
              contexts(first: 60) {
                nodes {
                  ... on CheckRun { __typename name status conclusion detailsUrl }
                  ... on StatusContext { __typename context state targetUrl }
                }
              }
            }
          }
        }
      }
      timelineItems(last: 60, itemTypes: [PULL_REQUEST_COMMIT, ISSUE_COMMENT, PULL_REQUEST_REVIEW, READY_FOR_REVIEW_EVENT, CONVERT_TO_DRAFT_EVENT, REVIEW_REQUESTED_EVENT]) {
        nodes {
          __typename
          ... on PullRequestCommit {
            commit {
              abbreviatedOid
              messageHeadline
              committedDate
              author { name user { login } }
            }
          }
          ... on IssueComment {
            author { login }
            body
            createdAt
          }
          ... on PullRequestReview {
            author { login }
            state
            body
            submittedAt
            comments(first: 20) {
              nodes {
                path
                line
                originalLine
                body
                createdAt
                author { login }
              }
            }
          }
          ... on ReadyForReviewEvent { createdAt actor { login } }
          ... on ConvertToDraftEvent { createdAt actor { login } }
          ... on ReviewRequestedEvent {
            createdAt
            actor { login }
            requestedReviewer {
              ... on User { login }
              ... on Team { name }
            }
          }
        }
      }
    }
  }
}`;

function getStore() {
  let store = globalThis[STORE_SYM];
  if (!store) {
    store = {
      prs: [],
      totalCount: 0,
      viewerLogin: null,
      loading: false,
      enriching: false,
      error: null,
      lastFetchAt: 0,
      fetchSeq: 0,
      detailCache: new Map(),
      diffCache: new Map(),
      repoCache: new Map(),
      listeners: new Set(),
      loadedCache: false,
    };
    globalThis[STORE_SYM] = store;
  }
  if (!store.loadedCache) {
    store.loadedCache = true;
    try {
      const cached = JSON.parse(localStorage.getItem(CACHE_KEY) ?? "null");
      if (cached && Array.isArray(cached.prs)) {
        store.prs = cached.prs;
        store.totalCount = cached.totalCount ?? cached.prs.length;
        store.viewerLogin = cached.viewerLogin ?? null;
        store.lastFetchAt = cached.fetchedAt ?? 0;
      }
    } catch {}
  }
  return store;
}

function saveStoreCache(store) {
  try {
    localStorage.setItem(CACHE_KEY, JSON.stringify({
      prs: store.prs,
      totalCount: store.totalCount,
      viewerLogin: store.viewerLogin,
      fetchedAt: store.lastFetchAt,
    }));
  } catch {}
}

function notifyStore(store) {
  for (const fn of store.listeners) {
    try { fn(); } catch {}
  }
}

async function runGraphql(query, vars) {
  const args = ["api", "graphql", "-f", `query=${query}`];
  for (const [k, v] of Object.entries(vars ?? {})) {
    if (v === undefined || v === null) continue;
    if (typeof v === "number") args.push("-F", `${k}=${v}`);
    else args.push("-f", `${k}=${v}`);
  }
  const r = await exec("gh", args, { timeout: 25000 });
  if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());
  const parsed = JSON.parse(r.stdout);
  if (parsed.errors?.length && !parsed.data) throw new Error(parsed.errors[0].message);
  return parsed.data;
}

function activeLocation() {
  const space = spaces().find(s => s.active), f = focused();
  const pane = f?.pane ? panes().find(p => p.pane === f.pane) : null;
  const on = f?.pane === null ? (f.terminal?.includes("/") ? f.terminal.split("/")[0] : null) : space?.machine ?? null;
  const cwd = pane?.cwd || f?.cwd || space?.folder || null;
  return { cwd, on };
}

function parseGitHubRemote(url) {
  if (!url) return null;
  const trimmed = url.trim().replace(/\.git$/, "");
  const ssh = /^git@[^:]+:([^/]+\/[^/]+)$/.exec(trimmed);
  if (ssh) return ssh[1];
  const https = /^https?:\/\/[^/]+\/([^/]+\/[^/]+)$/.exec(trimmed);
  if (https) return https[1];
  const sshUrl = /^ssh:\/\/[^/]+\/([^/]+\/[^/]+)$/.exec(trimmed);
  if (sshUrl) return sshUrl[1];
  return null;
}

function relTime(iso) {
  if (!iso) return "";
  const sec = Math.max(0, Math.floor((Date.now() - Date.parse(iso)) / 1000));
  if (sec < 60) return "now";
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h`;
  const d = Math.floor(hr / 24);
  if (d < 30) return `${d}d`;
  return `${Math.floor(d / 30)}mo`;
}

function prKey(pr) {
  return `${pr.repo}#${pr.number}`;
}

function shortRepo(repo) {
  if (!repo) return "";
  const idx = repo.indexOf("/");
  return idx >= 0 ? repo.slice(idx + 1) : repo;
}

function parseSummary(node, prevByKey) {
  if (!node?.number || !node.repository?.nameWithOwner || node.repository.isArchived) return null;
  const repo = node.repository.nameWithOwner;
  const [owner, name] = repo.split("/");
  const k = `${repo}#${node.number}`;
  const prev = prevByKey.get(k);
  const unchanged = Boolean(prev && prev.updatedAt === node.updatedAt);
  return {
    repo,
    owner,
    name: name || repo,
    number: node.number,
    title: node.title || "",
    url: node.url || "",
    isDraft: Boolean(node.isDraft),
    updatedAt: node.updatedAt || "",
    authorLogin: node.author?.login ?? null,
    mergeable: unchanged ? (prev.mergeable ?? null) : null,
    mergeStateStatus: unchanged ? (prev.mergeStateStatus ?? null) : null,
    mergeableAt: unchanged ? (prev.mergeableAt ?? null) : null,
    reviewDecision: node.reviewDecision || null,
    ciState: node.commits?.nodes?.[0]?.commit?.statusCheckRollup?.state ?? null,
    additions: node.additions ?? 0,
    deletions: node.deletions ?? 0,
    changedFiles: node.changedFiles ?? 0,
  };
}

function buildMergeableBatchQuery(batch) {
  const fields = batch.map((pr, i) =>
    `p${i}: repository(owner: ${JSON.stringify(pr.owner)}, name: ${JSON.stringify(pr.name)}) { pullRequest(number: ${pr.number}) { mergeable mergeStateStatus } }`
  ).join("\n");
  return `query {\n${fields}\n}`;
}

function hasConflict(pr) {
  return pr?.mergeable === "CONFLICTING" || pr?.mergeStateStatus === "DIRTY";
}

function normalizeCheck(node) {
  if (!node) return null;
  if (node.__typename === "CheckRun") {
    const c = node.conclusion;
    const status = node.status;
    let state = "PENDING";
    if (status === "COMPLETED") {
      if (c === "SUCCESS" || c === "NEUTRAL" || c === "SKIPPED") state = c === "SKIPPED" ? "SKIPPED" : "SUCCESS";
      else state = "FAILURE";
    }
    return { name: node.name || "check", state, detail: c || status || "", url: node.detailsUrl || null };
  }
  if (node.__typename === "StatusContext") {
    const s = node.state;
    const state = s === "SUCCESS" ? "SUCCESS" : (s === "FAILURE" || s === "ERROR") ? "FAILURE" : "PENDING";
    return { name: node.context || "status", state, detail: s || "", url: node.targetUrl || null };
  }
  return null;
}

function checkRank(state) {
  if (state === "FAILURE") return 0;
  if (state === "PENDING") return 1;
  if (state === "SUCCESS") return 2;
  return 3;
}

const untab = (text) => text.replace(/[^\t]*\t/g, (s) => s.slice(0, -1).padEnd((s.length - 1) - (s.length - 1) % 4 + 4));

function parsePatchRows(patch) {
  if (!patch) return { rows: [], truncated: false };
  const lines = patch.split("\n");
  const truncated = lines.length > MAX_DIFF_ROWS;
  const slice = truncated ? lines.slice(0, MAX_DIFF_ROWS) : lines;
  let oldLine = 0, newLine = 0;
  const rows = slice.map((line, index) => {
    const m = /^@@ -(\d+)(?:,\d+)? \+(\d+)/.exec(line);
    if (m) {
      oldLine = Number(m[1]);
      newLine = Number(m[2]);
      return { index, kind: "@", text: line };
    }
    const ch = line[0];
    if (ch === "+") return { index, kind: "+", oldLine: null, newLine: newLine++, text: untab(line.slice(1)) || " " };
    if (ch === "-") return { index, kind: "-", oldLine: oldLine++, newLine: null, text: untab(line.slice(1)) || " " };
    if (ch === " ") return { index, kind: " ", oldLine: oldLine++, newLine: newLine++, text: untab(line.slice(1)) || " " };
    return { index, kind: "", oldLine: null, newLine: null, text: untab(line) };
  });
  return { rows, truncated };
}

function fileStatusLetter(status) {
  if (status === "added") return "A";
  if (status === "removed") return "D";
  if (status === "renamed") return "R";
  if (status === "copied") return "C";
  return "M";
}

function openExternal(url) {
  if (!url) return;
  const cmd = window()?.platform === "linux" ? "xdg-open" : "open";
  exec(cmd, [url], { timeout: 5000 }).catch(() => {});
}

function pill(text, fg, bg, borderColor) {
  const el = div().px(5).py(1).rounded(4).text_size(10).flex_none().text_color(fg).bg(bg);
  return borderColor ? el.border_1().border_color(borderColor).child(text) : el.child(text);
}

function ciGlyph(state, t) {
  if (state === "SUCCESS") return div().text_size(11).font_semibold().flex_none().text_color(t.ansi2).child("✓");
  if (state === "FAILURE" || state === "ERROR") return div().text_size(11).font_semibold().flex_none().text_color(t.ansi1).child("✗");
  if (state === "PENDING" || state === "EXPECTED") return div().text_size(10).flex_none().text_color(t.ansi3).child("●");
  return null;
}

export default class MyGitHub extends View {
  init(_props, cx) {
    this.store = getStore();
    this.handle = cx.focus_handle();
    this.listScroll = ScrollHandle.new();
    this.detailScroll = ScrollHandle.new();
    this.diffScroll = ScrollHandle.new();

    this.onStoreUpdate = () => cx.notify();
    this.store.listeners.add(this.onStoreUpdate);

    // Repo detection & filtering
    this.locKey = null;
    this.currentRepo = null;
    this.filterMode = "auto"; // "auto" | "all" | "custom"
    this.scopeFilter = "authored"; // "both" | "authored" | "review"
    this.selectedRepos = new Set();
    this.filterOpen = false;
    this.collapsedRepos = new Set();
    // Navigation & detail state
    this.selected = null;
    this.mode = "list"; // "list" | "detail" | "diff"
    this.detail = null;
    this.detailLoading = false;
    this.detailError = null;
    this.checksExpanded = false;

    // PR actions (approve / merge / admin-merge / close)
    this.actionBusy = false;
    this.actionError = null;

    // Diff & review state (drafts scoped per PR key)
    this.diffFiles = [];
    this.diffHeadSha = null;
    this.diffLoading = false;
    this.diffError = null;
    this.activeFile = null;
    this.copiedSeq = 0;
    this.inlineTarget = null;
    this.prCommentDrafts = new Map();
    this.reviewBodyDrafts = new Map();
    this.pendingCommentsByPr = new Map();
    this.nextCommentId = 1;
    this.reviewBusy = false;
    this.reviewError = null;
    this.commentBusy = false;
    this.commentError = null;

    // Inputs
    this.typing = false;
    this.prCommentText = "";
    this.prCommentState = TextareaState.new({ placeholder: "Comment on PR…", rows: 2 });
    this.prCommentState.set_auto_grow(1, 5);
    this.prCommentState.on("change", (_e, cx) => {
      const had = Boolean(this.prCommentText.trim());
      this.prCommentText = this.prCommentState.value();
      if (this.selected) this.prCommentDrafts.set(prKey(this.selected), this.prCommentText);
      if (had !== Boolean(this.prCommentText.trim())) cx.notify();
    });
    this.prCommentState.on("submit", (e, cx) => { if (e?.secondary) this.submitPrComment(cx); });
    this.prCommentState.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
    this.prCommentState.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });

    this.inlineCommentText = "";
    this.inlineCommentState = TextareaState.new({ placeholder: "Line comment…", rows: 2 });
    this.inlineCommentState.set_auto_grow(1, 5);
    this.inlineCommentState.on("change", (_e, cx) => {
      const had = Boolean(this.inlineCommentText.trim());
      this.inlineCommentText = this.inlineCommentState.value();
      if (had !== Boolean(this.inlineCommentText.trim())) cx.notify();
    });
    this.inlineCommentState.on("submit", (e, cx) => {
      if (!e?.secondary) return;
      if (this.isOwnPr(this.selected, this.detail)) this.submitSingleInlineComment(cx);
      else this.addPendingInlineComment(cx);
    });
    this.inlineCommentState.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
    this.inlineCommentState.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });

    this.reviewBodyText = "";
    this.reviewBodyState = InputState.new({ placeholder: "Review summary (optional)…" });
    this.reviewBodyState.on("change", (_e, cx) => {
      const had = Boolean(this.reviewBodyText.trim());
      this.reviewBodyText = this.reviewBodyState.value();
      if (this.selected) this.reviewBodyDrafts.set(prKey(this.selected), this.reviewBodyText);
      if (had !== Boolean(this.reviewBodyText.trim())) cx.notify();
    });
    this.reviewBodyState.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
    this.reviewBodyState.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });

    this.detailSeq = 0;
    this.diffSeq = 0;
    this.scrollBottomPending = 0;

    if (!checking()) {
      this.syncActiveRepo(cx);
      const stale = Date.now() - this.store.lastFetchAt > 30_000 || !this.store.prs.length;
      if (stale && !this.store.loading) this.refreshList(cx);
      cx.timer.every(POLL_MS, cx => {
        if (window()?.active !== false && !this.store.loading) this.refreshList(cx);
      });
      cx.spawn(async cx => {
        for (;;) {
          const cmd = await nextCommand();
          if (cmd === "focus") {
            this.handle.focus();
          } else if (cmd === "diff" && !this.typing && this.mode === "detail" && this.selected) {
            this.openDiff(cx);
          } else if (cmd === "open" && !this.typing && this.selected && (this.mode === "detail" || this.mode === "diff")) {
            const url = this.detail?.url || this.selected.url;
            openExternal(this.mode === "diff" && url ? `${url}/files` : url);
          } else if (cmd === "merge" && !this.typing && this.mode === "detail" && this.selected && !(this.detail ? this.detail.isDraft : this.selected.isDraft) && this.detail?.headRefOid && !this.actionBusy) {
            this.runPrAction("merge", cx);
          } else if (cmd === "admin_merge" && !this.typing && this.mode === "detail" && this.selected && !(this.detail ? this.detail.isDraft : this.selected.isDraft) && this.detail?.headRefOid && !this.actionBusy) {
            this.runPrAction("admin-merge", cx);
          } else if (cmd === "close" && !this.typing && this.mode === "detail" && this.selected && !this.actionBusy) {
            this.runPrAction("close", cx);
          }
        }
      });
    }
  }

  close() {
    this.store.listeners.delete(this.onStoreUpdate);
  }

  getPendingComments(pr) {
    if (!pr) return [];
    const k = prKey(pr);
    let list = this.pendingCommentsByPr.get(k);
    if (!list) { list = []; this.pendingCommentsByPr.set(k, list); }
    return list;
  }

  syncActiveRepo(cx) {
    if (checking()) return;
    const loc = activeLocation();
    if (!loc.cwd) return; // keep last known workspace repo when focus is inside the sidebar mod
    const k = JSON.stringify(loc);
    if (k === this.locKey) return;
    this.locKey = k;
    if (this.store.repoCache.has(k)) {
      const repo = this.store.repoCache.get(k);
      if (repo !== this.currentRepo) { this.currentRepo = repo; cx.notify(); }
      return;
    }
    cx.spawn(async cx => {
      let repo = null;
      try {
        const r = await exec("git", ["remote", "get-url", "origin"], { cwd: loc.cwd, on: loc.on, timeout: 5000 });
        if (r.code === 0) repo = parseGitHubRemote(r.stdout);
      } catch {}
      this.store.repoCache.set(k, repo);
      if (this.locKey === k && this.currentRepo !== repo) {
        this.currentRepo = repo;
        cx.notify();
      }
    });
  }

  copyText(key, text, cx) {
    cx.write_to_clipboard(text);
    const seq = ++this.copiedSeq;
    this.copiedKey = key;
    cx.notify();
    cx.spawn(async cx => {
      await cx.sleep(1400);
      if (this.copiedSeq === seq) {
        this.copiedKey = null;
        cx.notify();
      }
    });
  }

  refreshList(cx) {
    const store = this.store;
    const seq = ++store.fetchSeq;
    store.loading = true;
    store.error = null;
    notifyStore(store);

    cx.spawn(async cx => {
      const prevByKey = new Map(store.prs.map(p => [prKey(p), p]));

      const fetchSource = async (q, relation) => {
        const out = [];
        let cursor = null;
        let pageSize = 40;
        while (out.length < MAX_PRS) {
          if (seq !== store.fetchSeq) return out;
          let data = null;
          for (let attempt = 0; attempt < 3; attempt++) {
            try {
              data = await runGraphql(LIST_QUERY, { q, cursor, first: pageSize });
              break;
            } catch (e) {
              if (attempt === 2) throw e;
              pageSize = Math.max(15, Math.floor(pageSize / 2));
              await cx.sleep(500 * (attempt + 1));
            }
          }
          if (seq !== store.fetchSeq) return out;
          if (data?.viewer?.login) store.viewerLogin = data.viewer.login;
          const search = data?.search;
          if (!search) break;
          for (const node of search.nodes ?? []) {
            const pr = parseSummary(node, prevByKey);
            if (!pr) continue;
            pr.relation = relation;
            out.push(pr);
          }
          if (!search.pageInfo?.hasNextPage || !search.pageInfo?.endCursor) break;
          cursor = search.pageInfo.endCursor;
        }
        return out;
      };

      try {
        // Phase 1: fetch authored + review-requested in parallel WITHOUT mergeable (fast, no 502s)
        const [authored, reviewReqs] = await Promise.all([
          fetchSource("is:open is:pr archived:false author:@me sort:updated-desc", "authored"),
          fetchSource("is:open is:pr archived:false review-requested:@me sort:updated-desc", "review"),
        ]);
        if (seq !== store.fetchSeq) return;

        const merged = new Map();
        for (const pr of authored) merged.set(prKey(pr), pr);
        for (const pr of reviewReqs) {
          const k = prKey(pr);
          if (!merged.has(k)) merged.set(k, pr);
        }
        const collected = [...merged.values()].sort((a, b) => Date.parse(b.updatedAt || 0) - Date.parse(a.updatedAt || 0));

        store.prs = collected;
        store.totalCount = collected.length;
        store.lastFetchAt = Date.now();
        store.loading = false;
        saveStoreCache(store);
        notifyStore(store);

        // Phase 2: delta mergeable enrichment ONLY for PRs that are new, updated, or UNKNOWN
        const needMergeable = collected.filter(p => !p.mergeable || p.mergeable === "UNKNOWN" || p.mergeableAt !== p.updatedAt);
        if (!needMergeable.length) return;
        store.enriching = true;
        notifyStore(store);

        const batches = [];
        for (let i = 0; i < needMergeable.length; i += MERGEABLE_BATCH) {
          batches.push(needMergeable.slice(i, i + MERGEABLE_BATCH));
        }

        // Run up to 2 batches concurrently in the background, patching in-place without truncating
        for (let i = 0; i < batches.length; i += 2) {
          if (seq !== store.fetchSeq) return;
          const pair = batches.slice(i, i + 2);
          await Promise.all(pair.map(async batch => {
            try {
              const data = await runGraphql(buildMergeableBatchQuery(batch), {});
              if (seq !== store.fetchSeq || !data) return;
              batch.forEach((pr, idx) => {
                const res = data[`p${idx}`]?.pullRequest;
                if (!res) return;
                pr.mergeable = res.mergeable ?? pr.mergeable;
                pr.mergeStateStatus = res.mergeStateStatus ?? pr.mergeStateStatus;
                if (res.mergeable && res.mergeable !== "UNKNOWN") pr.mergeableAt = pr.updatedAt;
              });
            } catch {}
          }));
          if (seq !== store.fetchSeq) return;
          saveStoreCache(store);
          notifyStore(store);
        }
      } catch (e) {
        if (seq === store.fetchSeq) store.error = String(e?.message ?? e).split("\n")[0];
      } finally {
        if (seq === store.fetchSeq) {
          store.loading = false;
          store.enriching = false;
          notifyStore(store);
        }
      }
    });
  }

  loadDraftsForPr(pr) {
    const k = prKey(pr);
    const cDraft = this.prCommentDrafts.get(k) ?? "";
    this.prCommentText = cDraft;
    this.prCommentState.set_value(cDraft);
    const rDraft = this.reviewBodyDrafts.get(k) ?? "";
    this.reviewBodyText = rDraft;
    this.reviewBodyState.set_value(rDraft);
  }

  openPr(pr, cx) {
    this.selected = pr;
    this.mode = "detail";
    this.filterOpen = false;
    this.actionError = null;
    this.detailError = null;
    this.commentError = null;
    this.checksExpanded = false;
    this.loadDraftsForPr(pr);
    this.detail = this.store.detailCache.get(prKey(pr)) ?? null;
    this.handle.focus();
    this.loadDetail(pr, cx);
    if (this.detail) this.scheduleScrollBottom(cx);
  }

  scheduleScrollBottom(cx) {
    this.scrollBottomPending = 2;
    const seq = this.detailSeq;
    cx.spawn(async cx => {
      await cx.sleep(30);
      if (this.selected && this.mode === "detail" && this.detailSeq === seq) {
        this.scrollBottomPending = 1;
        cx.notify();
      }
      await cx.sleep(170);
      if (this.selected && this.mode === "detail" && this.detailSeq === seq) {
        this.scrollBottomPending = 1;
        cx.notify();
      }
    });
  }

  loadDetail(pr, cx) {
    const seq = ++this.detailSeq;
    const targetKey = prKey(pr);
    this.detailLoading = true;
    this.detailError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const data = await runGraphql(DETAIL_QUERY, {
          owner: pr.owner,
          repo: pr.name,
          number: pr.number,
        });
        if (data?.viewer?.login) this.store.viewerLogin = data.viewer.login;
        if (seq !== this.detailSeq || !this.selected || prKey(this.selected) !== targetKey) return;
        const repoData = data?.repository;
        const detail = repoData?.pullRequest;
        if (!detail) throw new Error("Pull request not found");
        detail._repoMerge = {
          merge: repoData.mergeCommitAllowed !== false,
          squash: repoData.squashMergeAllowed !== false,
          rebase: repoData.rebaseMergeAllowed !== false,
        };
        this.detail = detail;
        this.store.detailCache.set(targetKey, detail);
        // Also update summary in store so list reflects latest status immediately
        const idx = this.store.prs.findIndex(p => prKey(p) === targetKey);
        if (idx >= 0) {
          this.store.prs[idx].mergeable = detail.mergeable ?? this.store.prs[idx].mergeable;
          this.store.prs[idx].mergeStateStatus = detail.mergeStateStatus ?? this.store.prs[idx].mergeStateStatus;
          this.store.prs[idx].reviewDecision = detail.reviewDecision ?? this.store.prs[idx].reviewDecision;
          this.store.prs[idx].ciState = detail.commits?.nodes?.[0]?.commit?.statusCheckRollup?.state ?? this.store.prs[idx].ciState;
          saveStoreCache(this.store);
        }
        if (this.mode === "detail") {
          this.handle.focus();
          this.scheduleScrollBottom(cx);
        }
      } catch (e) {
        if (seq === this.detailSeq) this.detailError = String(e?.message ?? e).split("\n")[0];
      } finally {
        if (seq === this.detailSeq) {
          this.detailLoading = false;
          cx.notify();
        }
      }
    });
  }

  openDiff(cx) {
    if (!this.selected) return;
    this.mode = "diff";
    this.diffError = null;
    this.reviewError = null;
    this.inlineTarget = null;
    const k = prKey(this.selected);
    const cached = this.store.diffCache.get(k);
    if (cached && Array.isArray(cached.files)) {
      this.diffFiles = cached.files;
      this.diffHeadSha = cached.headSha ?? null;
      if (!this.activeFile || !cached.files.some(f => f.filename === this.activeFile)) {
        this.activeFile = cached.files[0]?.filename ?? null;
      }
    } else {
      this.diffFiles = [];
      this.diffHeadSha = null;
      this.activeFile = null;
    }
    this.handle.focus();
    this.loadDiff(this.selected, cx);
  }

  loadDiff(pr, cx) {
    const seq = ++this.diffSeq;
    const targetKey = prKey(pr);
    this.diffLoading = true;
    this.diffError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const [filesRes, shaRes] = await Promise.all([
          exec("gh", ["api", "--paginate", "--slurp", `repos/${pr.owner}/${pr.name}/pulls/${pr.number}/files?per_page=100`], { timeout: 25000 }),
          exec("gh", ["api", `repos/${pr.owner}/${pr.name}/pulls/${pr.number}`, "--jq", ".head.sha"], { timeout: 15000 }),
        ]);
        if (filesRes.code !== 0) throw new Error((filesRes.stderr || filesRes.stdout || `gh exited ${filesRes.code}`).trim());
        const headSha = shaRes.code === 0 ? shaRes.stdout.trim() : (this.detail?.headRefOid ?? null);
        const pages = JSON.parse(filesRes.stdout);
        const flat = Array.isArray(pages) ? pages.flat() : [];
        const files = flat.map(f => {
          const parsed = parsePatchRows(f.patch);
          return {
            filename: f.filename,
            previousFilename: f.previous_filename ?? null,
            status: f.status,
            additions: f.additions ?? 0,
            deletions: f.deletions ?? 0,
            rows: parsed.rows,
            truncated: parsed.truncated,
            hasPatch: Boolean(f.patch),
          };
        });
        if (seq !== this.diffSeq || !this.selected || prKey(this.selected) !== targetKey) return;
        this.diffFiles = files;
        this.diffHeadSha = headSha || null;
        this.store.diffCache.set(targetKey, { headSha: this.diffHeadSha, files });
        if (!this.activeFile || !files.some(f => f.filename === this.activeFile)) {
          this.activeFile = files[0]?.filename ?? null;
        }
      } catch (e) {
        if (seq === this.diffSeq) this.diffError = String(e?.message ?? e).split("\n")[0];
      } finally {
        if (seq === this.diffSeq) {
          this.diffLoading = false;
          cx.notify();
        }
      }
    });
  }

  submitPrComment(cx) {
    const pr = this.selected;
    const body = this.prCommentText.trim();
    if (!pr || !body || this.commentBusy) return;
    const targetKey = prKey(pr);
    this.commentBusy = true;
    this.commentError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const r = await exec("gh", ["pr", "comment", String(pr.number), "--repo", pr.repo, "--body", body], { timeout: 20000 });
        if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());
        this.prCommentDrafts.delete(targetKey);
        if (this.selected && prKey(this.selected) === targetKey) {
          this.prCommentText = "";
          this.prCommentState.set_value("");
          this.prCommentState.blur();
          this.handle.focus();
          this.loadDetail(pr, cx);
        }
      } catch (e) {
        if (this.selected && prKey(this.selected) === targetKey) {
          this.commentError = String(e?.message ?? e).split("\n")[0];
        }
      } finally {
        this.commentBusy = false;
        cx.notify();
      }
    });
  }

  buildPrActionArgs(action, pr, detail) {
    if (action === "approve") {
      return ["pr", "review", String(pr.number), "--repo", pr.repo, "--approve"];
    }
    if (action === "ready") {
      return ["pr", "ready", String(pr.number), "--repo", pr.repo];
    }
    if (action === "close") {
      return ["pr", "close", String(pr.number), "--repo", pr.repo];
    }
    if (action === "merge" || action === "admin-merge") {
      const headSha = detail?.headRefOid;
      if (!headSha) throw new Error("PR head commit not loaded yet — refresh and retry");
      const mergePrefs = detail?._repoMerge ?? { squash: true, merge: true, rebase: true };
      const mergeFlag = mergePrefs.squash ? "--squash" : mergePrefs.merge ? "--merge" : "--rebase";
      const args = ["pr", "merge", String(pr.number), "--repo", pr.repo, mergeFlag, "--match-head-commit", headSha];
      if (action === "admin-merge") args.push("--admin");
      return args;
    }
    throw new Error(`Unknown action: ${action}`);
  }

  runPrAction(action, cx) {
    const pr = this.selected;
    const d = this.detail;
    if (!pr || this.actionBusy) return;
    const targetKey = prKey(pr);
    let args;
    try {
      args = this.buildPrActionArgs(action, pr, d);
    } catch (e) {
      this.actionError = String(e?.message ?? e);
      cx.notify();
      return;
    }
    this.actionBusy = true;
    this.actionError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const r = await exec("gh", args, { timeout: 25000 });
        if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());

        if (action === "merge" || action === "admin-merge" || action === "close") {
          this.store.prs = this.store.prs.filter(p => prKey(p) !== targetKey);
          this.store.totalCount = Math.max(0, this.store.totalCount - 1);
          this.store.detailCache.delete(targetKey);
          this.store.diffCache.delete(targetKey);
          saveStoreCache(this.store);
          notifyStore(this.store);
          if (this.selected && prKey(this.selected) === targetKey) this.backToList(cx);
        } else if (action === "ready") {
          pr.isDraft = false;
          const inList = this.store.prs.find(p => prKey(p) === targetKey);
          if (inList) inList.isDraft = false;
          if (this.detail && this.selected && prKey(this.selected) === targetKey) this.detail.isDraft = false;
          const cached = this.store.detailCache.get(targetKey);
          if (cached) cached.isDraft = false;
          saveStoreCache(this.store);
          notifyStore(this.store);
          if (this.selected && prKey(this.selected) === targetKey) this.loadDetail(pr, cx);
        } else if (this.selected && prKey(this.selected) === targetKey) {
          this.loadDetail(pr, cx);
        }
      } catch (e) {
        if (this.selected && prKey(this.selected) === targetKey) {
          this.actionError = String(e?.message ?? e).split("\n")[0];
        }
      } finally {
        this.actionBusy = false;
        cx.notify();
      }
    });
  }

  openInlineComposer(path, line, side, cx) {
    if (this.inlineTarget?.path === path && this.inlineTarget?.line === line && this.inlineTarget?.side === side) {
      this.closeInlineComposer(cx);
      return;
    }
    this.inlineTarget = { path, line, side };
    this.inlineCommentText = "";
    this.inlineCommentState.set_value("");
    this.inlineCommentState.focus();
    cx.notify();
  }

  closeInlineComposer(cx) {
    this.inlineTarget = null;
    this.inlineCommentText = "";
    this.inlineCommentState.set_value("");
    this.inlineCommentState.blur();
    this.handle.focus();
    cx.notify();
  }

  addPendingInlineComment(cx) {
    const body = this.inlineCommentText.trim();
    if (!this.selected || !this.inlineTarget || !body) return;
    this.getPendingComments(this.selected).push({
      id: this.nextCommentId++,
      path: this.inlineTarget.path,
      line: this.inlineTarget.line,
      side: this.inlineTarget.side,
      body,
    });
    this.closeInlineComposer(cx);
  }

  submitSingleInlineComment(cx) {
    const pr = this.selected;
    const target = this.inlineTarget;
    const body = this.inlineCommentText.trim();
    if (!pr || !target || !body || this.reviewBusy) return;
    const commitId = this.diffHeadSha ?? this.detail?.headRefOid;
    if (!commitId) {
      this.reviewError = "PR head commit not loaded yet — refresh and retry";
      cx.notify();
      return;
    }
    const targetKey = prKey(pr);
    this.reviewBusy = true;
    this.reviewError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const args = [
          "api", `repos/${pr.owner}/${pr.name}/pulls/${pr.number}/comments`, "-X", "POST",
          "-f", `body=${body}`,
          "-f", `commit_id=${commitId}`,
          "-f", `path=${target.path}`,
          "-F", `line=${target.line}`,
          "-f", `side=${target.side}`,
        ];
        const r = await exec("gh", args, { timeout: 25000 });
        if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());
        if (this.selected && prKey(this.selected) === targetKey) {
          this.closeInlineComposer(cx);
          this.loadDetail(pr, cx);
        }
      } catch (e) {
        if (this.selected && prKey(this.selected) === targetKey) {
          this.reviewError = String(e?.message ?? e).split("\n")[0];
        }
      } finally {
        this.reviewBusy = false;
        cx.notify();
      }
    });
  }

  submitDiffSinglePrComment(cx) {
    const pr = this.selected;
    const body = this.reviewBodyText.trim();
    if (!pr || !body || this.reviewBusy) return;
    const targetKey = prKey(pr);
    this.reviewBusy = true;
    this.reviewError = null;
    cx.notify();

    cx.spawn(async cx => {
      try {
        const r = await exec("gh", ["pr", "comment", String(pr.number), "--repo", pr.repo, "--body", body], { timeout: 20000 });
        if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());
        this.reviewBodyDrafts.delete(targetKey);
        if (this.selected && prKey(this.selected) === targetKey) {
          this.reviewBodyText = "";
          this.reviewBodyState.set_value("");
          this.reviewBodyState.blur();
          this.handle.focus();
          this.loadDetail(pr, cx);
        }
      } catch (e) {
        if (this.selected && prKey(this.selected) === targetKey) {
          this.reviewError = String(e?.message ?? e).split("\n")[0];
        }
      } finally {
        this.reviewBusy = false;
        cx.notify();
      }
    });
  }

  removePendingComment(id, cx) {
    if (!this.selected) return;
    const k = prKey(this.selected);
    this.pendingCommentsByPr.set(k, this.getPendingComments(this.selected).filter(c => c.id !== id));
    cx.notify();
  }

  submitReview(event, cx) {
    const pr = this.selected;
    if (!pr || this.reviewBusy) return;
    if (this.isOwnPr(pr, this.detail)) {
      this.submitDiffSinglePrComment(cx);
      return;
    }
    const targetKey = prKey(pr);
    const body = this.reviewBodyText.trim();
    const comments = this.getPendingComments(pr).slice();
    if ((event === "COMMENT" || event === "REQUEST_CHANGES") && !body && !comments.length) {
      this.reviewError = "Add a summary or an inline comment first";
      cx.notify();
      return;
    }
    this.reviewBusy = true;
    this.reviewError = null;
    cx.notify();

    const commitId = this.diffHeadSha ?? this.detail?.headRefOid ?? null;

    cx.spawn(async cx => {
      try {
        const args = ["api", `repos/${pr.owner}/${pr.name}/pulls/${pr.number}/reviews`, "-X", "POST", "-f", `event=${event}`];
        if (commitId) args.push("-f", `commit_id=${commitId}`);
        if (body) args.push("-f", `body=${body}`);
        for (const c of comments) {
          args.push("-f", `comments[][path]=${c.path}`);
          args.push("-F", `comments[][line]=${c.line}`);
          args.push("-f", `comments[][side]=${c.side}`);
          args.push("-f", `comments[][body]=${c.body}`);
        }
        const r = await exec("gh", args, { timeout: 25000 });
        if (r.code !== 0) throw new Error((r.stderr || r.stdout || `gh exited ${r.code}`).trim());
        this.pendingCommentsByPr.delete(targetKey);
        this.reviewBodyDrafts.delete(targetKey);
        if (this.selected && prKey(this.selected) === targetKey) {
          this.reviewBodyText = "";
          this.reviewBodyState.set_value("");
          this.reviewBodyState.blur();
          this.inlineTarget = null;
          this.mode = "detail";
          this.handle.focus();
          this.loadDetail(pr, cx);
        }
      } catch (e) {
        if (this.selected && prKey(this.selected) === targetKey) {
          this.reviewError = String(e?.message ?? e).split("\n")[0];
        }
      } finally {
        this.reviewBusy = false;
        cx.notify();
      }
    });
  }

  backFromDiff(cx) {
    this.inlineTarget = null;
    this.reviewError = null;
    this.mode = "detail";
    this.handle.focus();
    cx.notify();
  }

  backToList(cx) {
    this.selected = null;
    this.mode = "list";
    this.detail = null;
    this.detailError = null;
    this.detailLoading = false;
    this.commentError = null;
    this.actionError = null;
    this.inlineTarget = null;
    this.scrollBottomPending = 0;
    this.detailSeq++;
    this.diffSeq++;
    cx.notify();
  }

  handleEscape(cx) {
    if (this.typing) {
      this.prCommentState.blur();
      this.inlineCommentState.blur();
      this.reviewBodyState.blur();
      this.typing = false;
      this.handle.focus();
      cx.notify();
      return true;
    }
    if (this.mode === "diff") {
      if (this.inlineTarget) { this.closeInlineComposer(cx); return true; }
      this.backFromDiff(cx);
      return true;
    }
    if (this.mode === "detail" && this.selected) {
      this.backToList(cx);
      return true;
    }
    if (this.filterOpen) {
      this.filterOpen = false;
      cx.notify();
      return true;
    }
    return false;
  }

  isOwnPr(pr, detail) {
    const viewer = this.store.viewerLogin;
    const author = detail?.author?.login ?? pr?.authorLogin;
    if (!viewer || !author) return true; // fail closed: hide Approve until we know it's not ours
    return viewer.toLowerCase() === author.toLowerCase();
  }

  computeReposAndVisible() {
    const allPrs = this.store.prs;
    const scopedPrs = this.scopeFilter === "authored"
      ? allPrs.filter(pr => pr.relation !== "review")
      : this.scopeFilter === "review"
        ? allPrs.filter(pr => pr.relation === "review")
        : allPrs;
    const repoCounts = new Map();
    const repoOrder = [];
    for (const pr of scopedPrs) {
      if (!repoCounts.has(pr.repo)) repoOrder.push(pr.repo);
      repoCounts.set(pr.repo, (repoCounts.get(pr.repo) ?? 0) + 1);
    }

    const matchedCurrent = this.currentRepo
      ? repoOrder.find(r => r.toLowerCase() === this.currentRepo.toLowerCase()) ?? null
      : null;

    let activeRepos = null;
    let filterLabel = "All";

    if (this.filterMode === "auto") {
      if (matchedCurrent) {
        activeRepos = new Set([matchedCurrent]);
        filterLabel = shortRepo(matchedCurrent);
      } else {
        filterLabel = "All";
      }
    } else if (this.filterMode === "custom" && this.selectedRepos.size > 0) {
      activeRepos = this.selectedRepos;
      filterLabel = this.selectedRepos.size === 1
        ? shortRepo([...this.selectedRepos][0])
        : `${this.selectedRepos.size} repos`;
    }
    if (this.scopeFilter === "review") filterLabel = `${filterLabel} · rev`;
    else if (this.scopeFilter === "authored") filterLabel = `${filterLabel} · mine`;

    const visible = activeRepos ? scopedPrs.filter(pr => activeRepos.has(pr.repo)) : scopedPrs;
    const groups = [];
    const byRepo = new Map();
    for (const pr of visible) {
      let g = byRepo.get(pr.repo);
      if (!g) {
        g = { repo: pr.repo, name: shortRepo(pr.repo), prs: [] };
        byRepo.set(pr.repo, g);
        groups.push(g);
      }
      g.prs.push(pr);
    }

    return { repoCounts, repoOrder, matchedCurrent, activeRepos, filterLabel, visible, groups };
  }

  toggleRepoFilter(repo, cx) {
    if (this.filterMode !== "custom") {
      this.selectedRepos = new Set([repo]);
      this.filterMode = "custom";
    } else {
      if (this.selectedRepos.has(repo)) this.selectedRepos.delete(repo);
      else this.selectedRepos.add(repo);
      if (this.selectedRepos.size === 0) this.filterMode = "all";
    }
    cx.notify();
  }

  renderStatusPills(pr, t) {
    const items = [];
    if (pr.ciState === "FAILURE" || pr.ciState === "ERROR") items.push(pill("ci", t.ansi1, t.ansi1 + "22"));
    else if (pr.ciState === "PENDING" || pr.ciState === "EXPECTED") items.push(pill("ci", t.ansi3, t.ansi3 + "1c"));
    if (hasConflict(pr)) items.push(pill("conflict", t.ansi1, t.ansi1 + "22"));
    if (pr.isDraft) items.push(pill("draft", t.dim, t.raised));
    else if (pr.reviewDecision === "APPROVED") items.push(pill("approved", t.ansi2, t.ansi2 + "22"));
    else if (pr.reviewDecision === "CHANGES_REQUESTED") items.push(pill("changes", t.ansi1, t.ansi1 + "22"));
    return items;
  }

  renderList(t, bare, cx) {
    const store = this.store;
    const { repoCounts, repoOrder, matchedCurrent, activeRepos, filterLabel, visible, groups } = this.computeReposAndVisible();
    const isFiltered = Boolean(activeRepos);
    const countLabel = isFiltered ? `${visible.length}/${store.prs.length}` : `${store.prs.length}`;

    return v_flex().size_full().min_h(0)
      .child(h_flex().h(bare ? 32 : 42).flex_none().px(12).gap(6).items_center()
        .when(!bare, el => el.border_b(1).border_color(t.border))
        .child(svg("mods/my-github/github.svg").size(14).flex_none().text_color(t.muted))
        .child((bare ? div().font_medium() : div().font_semibold()).child("GitHub"))
        .child(div().px(5).py(1).rounded(4).border_1().border_color(t.border).text_size(10).text_color(t.muted).child(`${countLabel} PRs`))
        .child(div().flex_1())
        .child(h_flex().id("gh-filter-btn").h(24).px(7).gap(4).items_center().rounded(6).cursor_pointer()
          .text_size(11).border_1().border_color(isFiltered || this.filterOpen ? t.accent : t.border)
          .bg(this.filterOpen ? t.selected : isFiltered ? t.raised : t.background)
          .text_color(isFiltered || this.filterOpen ? t.foreground : t.muted)
          .hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => { this.filterOpen = !this.filterOpen; this.handle.focus(); cx.notify(); })
          .child(div().max_w(110).truncate().child(filterLabel))
          .child(div().text_size(9).text_color(t.dim).child(this.filterOpen ? "▴" : "▾")))
        .when(store.loading || store.enriching, el => el.child(svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.muted).spin(900)))
        .child(div().id("gh-refresh").size(24).flex().items_center().justify_center().rounded(6).cursor_pointer()
          .text_size(13).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.refreshList(cx)).child("↻")))
      .when(this.filterOpen, el => el.child(
        v_flex().id("gh-filter-panel").flex_none().p(8).gap(6).bg(t.surface).border_b(1).border_color(t.border)
          .child(h_flex().gap(4).items_center()
            .child(div().id("gh-scp-both").px(6).py(2).rounded(5).cursor_pointer().text_size(10.5)
              .bg(this.scopeFilter === "both" ? t.selected : t.raised)
              .border_1().border_color(this.scopeFilter === "both" ? t.accent : t.border)
              .text_color(this.scopeFilter === "both" ? t.foreground : t.muted)
              .on_click((_e, cx) => { this.scopeFilter = "both"; cx.notify(); }).child("All PRs"))
            .child(div().id("gh-scp-mine").px(6).py(2).rounded(5).cursor_pointer().text_size(10.5)
              .bg(this.scopeFilter === "authored" ? t.selected : t.raised)
              .border_1().border_color(this.scopeFilter === "authored" ? t.accent : t.border)
              .text_color(this.scopeFilter === "authored" ? t.foreground : t.muted)
              .on_click((_e, cx) => { this.scopeFilter = "authored"; cx.notify(); }).child("Mine"))
            .child(div().id("gh-scp-rev").px(6).py(2).rounded(5).cursor_pointer().text_size(10.5)
              .bg(this.scopeFilter === "review" ? t.selected : t.raised)
              .border_1().border_color(this.scopeFilter === "review" ? t.accent : t.border)
              .text_color(this.scopeFilter === "review" ? t.foreground : t.muted)
              .on_click((_e, cx) => { this.scopeFilter = "review"; cx.notify(); }).child("To review"))
            .child(div().flex_1())
            .child(div().id("gh-flt-close").px(5).py(2).rounded(4).cursor_pointer().text_size(10.5).text_color(t.dim)
              .hover(s => s.bg(t.hover).text_color(t.foreground))
              .on_click((_e, cx) => { this.filterOpen = false; cx.notify(); })
              .child("Done")))
          .child(h_flex().gap(5).items_center()
            .child(div().id("gh-flt-auto").px(7).py(2).rounded(5).cursor_pointer().text_size(11)
              .bg(this.filterMode === "auto" ? t.selected : t.raised)
              .border_1().border_color(this.filterMode === "auto" ? t.accent : t.border)
              .text_color(this.filterMode === "auto" ? t.foreground : t.muted)
              .on_click((_e, cx) => { this.filterMode = "auto"; cx.notify(); })
              .child(matchedCurrent ? `Auto (${shortRepo(matchedCurrent)})` : "Auto"))
            .child(div().id("gh-flt-all").px(7).py(2).rounded(5).cursor_pointer().text_size(11)
              .bg(this.filterMode === "all" ? t.selected : t.raised)
              .border_1().border_color(this.filterMode === "all" ? t.accent : t.border)
              .text_color(this.filterMode === "all" ? t.foreground : t.muted)
              .on_click((_e, cx) => { this.filterMode = "all"; this.selectedRepos.clear(); cx.notify(); })
              .child("All repos")))
          .child(div().max_h(140).overflow_y_scrollbar()
            .child(h_flex().gap(4).flex_wrap().children(repoOrder.map(repo => {
              const on = activeRepos ? activeRepos.has(repo) : false;
              const count = repoCounts.get(repo) ?? 0;
              return h_flex().id(`gh-repo-chip-${repo}`).px(6).py(2).gap(4).items_center().rounded(5).cursor_pointer()
                .text_size(11).border_1().border_color(on ? t.accent : t.border)
                .bg(on ? t.selected : t.background)
                .text_color(on ? t.foreground : t.muted)
                .hover(s => s.bg(t.hover).text_color(t.foreground))
                .on_click((_e, cx) => this.toggleRepoFilter(repo, cx))
                .child(div().text_size(10).text_color(on ? t.accent : t.dim).child(on ? "✓" : "○"))
                .child(shortRepo(repo))
                .child(div().text_size(10).text_color(t.dim).child(String(count)));
            }))))
      ))
      .when(Boolean(store.error), el => el.child(div().px(12).py(6).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").border_b(1).border_color(t.border).child(store.error)))
      .child(div().flex_1().min_h(0).relative()
        .child(v_flex().id("gh-pr-list").absolute().inset_0().overflow_y_scroll().track_scroll(this.listScroll).p(6).gap(6)
          .children(groups.map(group => {
            const collapsed = this.collapsedRepos.has(group.repo);
            return v_flex().id(`grp-${group.repo}`).flex_none().gap(2)
              .child(h_flex().id(`grp-hdr-${group.repo}`).px(6).py(3).gap(6).items_center().rounded(5).cursor_pointer()
                .hover(s => s.bg(t.hover))
                .on_click((_e, cx) => {
                  if (collapsed) this.collapsedRepos.delete(group.repo);
                  else this.collapsedRepos.add(group.repo);
                  cx.notify();
                })
                .child(div().text_size(9.5).text_color(t.dim).child(collapsed ? "▸" : "▾"))
                .child(div().text_size(11).font_semibold().text_color(t.muted).truncate().child(group.name))
                .child(div().px(4).rounded(4).bg(t.raised).text_size(9.5).text_color(t.dim).child(String(group.prs.length)))
                .child(div().flex_1().h(1).bg(t.border)))
              .when(!collapsed, el => el.children(group.prs.map(pr => {
                const k = prKey(pr);
                return v_flex().id(`pr-${k}`).flex_none().px(8).py(5).gap(2).rounded(7).cursor_pointer()
                  .hover(s => s.bg(t.hover))
                  .on_click((_e, cx) => this.openPr(pr, cx))
                  .child(h_flex().w_full().min_w(0).gap(5).items_center()
                    .child(div().text_size(11).text_color(t.accent).flex_none().child(`#${pr.number}`))
                    .when(pr.relation === "review" && Boolean(pr.authorLogin), el => el.child(div().text_size(10.5).text_color(t.ansi5).truncate().child(`@${pr.authorLogin}`)))
                    .child(div().flex_1())
                    .children(this.renderStatusPills(pr, t))
                    .child(div().text_size(10).text_color(t.dim).flex_none().child(relTime(pr.updatedAt))))
                  .child(div().w_full().min_w(0).text_size(12.5).text_color(pr.isDraft ? t.muted : t.foreground).truncate().child(pr.title));
              })));
          }))
          .when(!visible.length, el => el.child(div().p(12).text_size(12).text_color(t.dim)
            .child(store.loading ? "Loading open pull requests…" : store.error ? "Could not load pull requests" : "No open pull requests"))))
        .child(Scrollbar.vertical("gh-pr-list").absolute().inset_0()));
  }

  renderReviewCard(item, idx, t, prId) {
    const author = item.author?.login ?? "ghost";
    const state = item.state;
    const inlineComments = item.comments?.nodes ?? [];
    if (!item.body?.trim() && !inlineComments.length && state === "COMMENTED") return null;

    let badge = null;
    let borderCol = t.border;
    if (state === "APPROVED") {
      badge = pill("approved", t.ansi2, t.ansi2 + "22");
      borderCol = t.ansi2 + "66";
    } else if (state === "CHANGES_REQUESTED") {
      badge = pill("changes requested", t.ansi1, t.ansi1 + "22");
      borderCol = t.ansi1 + "66";
    } else if (state === "DISMISSED") {
      badge = pill("dismissed", t.dim, t.raised);
    } else {
      badge = pill("reviewed", t.muted, t.raised);
    }

    return v_flex().id(`tl-rev-${prId}-${idx}`).flex_none().p(10).gap(6).rounded(8)
      .bg(t.surface).border_1().border_color(borderCol)
      .child(h_flex().gap(6).items_center()
        .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(`@${author}`))
        .child(badge)
        .child(div().flex_1())
        .child(div().text_size(10.5).text_color(t.dim).child(relTime(item.submittedAt))))
      .when(Boolean(item.body?.trim()), el => el.child(
        div().text_size(12).text_color(t.foreground)
          .child(TextView.markdown(`rev-body-${prId}-${idx}`, item.body.trim()).selectable(true))
      ))
      .when(inlineComments.length > 0, el => el.child(
        v_flex().gap(6).pt(2).children(inlineComments.map((c, ci) => {
          const line = c.line ?? c.originalLine;
          const loc = line ? `${c.path}:${line}` : c.path;
          const copyId = `rc-loc-${idx}-${ci}`;
          return v_flex().id(`tl-rc-${prId}-${idx}-${ci}`).p(8).gap(4).rounded(6).bg(t.background).border_1().border_color(t.border)
            .child(h_flex().gap(6).items_center()
              .child(div().text_size(10.5).font_family(settings().font_family ?? "JetBrains Mono").text_color(t.accent).truncate().flex_1().child(loc))
              .child(div().id(copyId).px(4).py(1).rounded(4).cursor_pointer().text_size(10)
                .text_color(this.copiedKey === copyId ? t.ansi2 : t.dim)
                .hover(s => s.bg(t.hover).text_color(t.foreground))
                .on_click((_e, cx) => this.copyText(copyId, loc, cx))
                .child(this.copiedKey === copyId ? "✓" : "⧉"))
              .child(div().text_size(10).text_color(t.dim).flex_none().child(relTime(c.createdAt))))
            .child(div().text_size(12).text_color(t.foreground)
              .child(TextView.markdown(`rc-body-${prId}-${idx}-${ci}`, (c.body || "").trim()).selectable(true)));
        }))
      ));
  }

  renderChecksBox(detail, t) {
    const rawContexts = detail.commits?.nodes?.[0]?.commit?.statusCheckRollup?.contexts?.nodes ?? [];
    const checks = rawContexts.map(normalizeCheck).filter(Boolean).sort((a, b) => checkRank(a.state) - checkRank(b.state));
    const failed = checks.filter(c => c.state === "FAILURE").length;
    const pending = checks.filter(c => c.state === "PENDING").length;
    const passed = checks.filter(c => c.state === "SUCCESS").length;

    let mergeText = "Ready to merge";
    let mergeColor = t.ansi2;
    if (detail.isDraft) { mergeText = "Draft pull request"; mergeColor = t.muted; }
    else if (hasConflict(detail)) { mergeText = "Has merge conflicts"; mergeColor = t.ansi1; }
    else if (detail.reviewDecision === "CHANGES_REQUESTED") { mergeText = "Changes requested"; mergeColor = t.ansi1; }
    else if (failed > 0) { mergeText = `${failed} failing check${failed === 1 ? "" : "s"}`; mergeColor = t.ansi1; }
    else if (pending > 0) { mergeText = `${pending} pending check${pending === 1 ? "" : "s"}`; mergeColor = t.ansi3; }
    else if (detail.reviewDecision === "REVIEW_REQUIRED") { mergeText = "Review required"; mergeColor = t.ansi3; }
    else if (detail.mergeStateStatus === "BEHIND") { mergeText = "Branch is behind base"; mergeColor = t.ansi3; }

    const shownChecks = this.checksExpanded ? checks : checks.filter(c => c.state !== "SUCCESS" && c.state !== "SKIPPED").slice(0, 12);
    const hiddenPassed = checks.length - shownChecks.length;

    return v_flex().id("gh-checks-box").flex_none().p(10).gap(6).rounded(8)
      .bg(t.surface).border_1().border_color(mergeColor + "66")
      .child(h_flex().gap(8).items_center()
        .child(div().size(8).rounded(4).flex_none().bg(mergeColor))
        .child(div().text_size(12).font_semibold().text_color(t.foreground).flex_1().child(mergeText))
        .when(checks.length > 0, el => el.child(h_flex().gap(6).items_center().text_size(11)
          .when(failed > 0, e => e.child(div().text_color(t.ansi1).child(`✗ ${failed}`)))
          .when(pending > 0, e => e.child(div().text_color(t.ansi3).child(`● ${pending}`)))
          .when(passed > 0, e => e.child(div().text_color(t.ansi2).child(`✓ ${passed}`))))))
      .when(shownChecks.length > 0, el => el.child(
        v_flex().gap(2).pt(2).children(shownChecks.map((c, i) =>
          h_flex().id(`chk-${i}`).px(6).py(3).gap(6).items_center().rounded(5)
            .when(Boolean(c.url), e => e.cursor_pointer().hover(s => s.bg(t.hover)).on_click(() => openExternal(c.url)))
            .child(ciGlyph(c.state, t) ?? div().text_size(10).text_color(t.dim).child("·"))
            .child(div().text_size(11.5).text_color(c.state === "FAILURE" ? t.ansi1 : t.foreground).truncate().flex_1().child(c.name))
            .when(Boolean(c.url), e => e.child(div().text_size(10).text_color(t.dim).child("↗")))
        ))
      ))
      .when(hiddenPassed > 0 || (this.checksExpanded && checks.length > 0), el => el.child(
        div().id("gh-checks-toggle").px(6).py(2).rounded(5).cursor_pointer().text_size(11).text_color(t.muted)
          .hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => { this.checksExpanded = !this.checksExpanded; cx.notify(); })
          .child(this.checksExpanded ? "Hide passing checks" : `Show all ${checks.length} checks (+${hiddenPassed} passed)`)
      ));
  }

  renderActionBar(pr, d, t, cx) {
    const own = this.isOwnPr(pr, d);
    const busy = this.actionBusy;
    const hasHead = Boolean(d?.headRefOid);
    const isDraft = Boolean(d ? d.isDraft : pr.isDraft);
    const btn = (id, label, shortcut, fg, bg, border, disabled, onClick) =>
      h_flex().id(id).h(25).px(8).gap(4).items_center().rounded(6).text_size(11)
        .bg(disabled ? t.background : bg).border_1().border_color(disabled ? t.border : border)
        .text_color(disabled ? t.dim : fg)
        .when(!disabled, e => e.cursor_pointer().hover(s => s.bg(t.hover)))
        .on_click((_e, cx) => { if (!disabled) onClick(cx); })
        .child(label)
        .when(Boolean(shortcut), el => el.child(div().text_size(9.5).text_color(t.dim).child(shortcut)));

    return h_flex().flex_none().px(8).py(6).gap(5).items_center().flex_wrap().border_t(1).border_color(t.border).bg(t.surface)
      .when(!own, el => el.child(btn("gh-act-approve", busy ? "…" : "Approve", null, t.ansi2, t.ansi2 + "22", t.ansi2 + "66", busy, cx => this.runPrAction("approve", cx))))
      .when(isDraft, el => el.child(btn("gh-act-ready", busy ? "…" : "Ready to review", null, t.ansi2, t.ansi2 + "1c", t.ansi2 + "55", busy, cx => this.runPrAction("ready", cx))))
      .when(!isDraft, el => el
        .child(btn("gh-act-merge", "Merge", "⌘M", t.ansi2, t.ansi2 + "1c", t.ansi2 + "55", busy || !hasHead, cx => this.runPrAction("merge", cx)))
        .child(btn("gh-act-admin-merge", "Admin", "⇧⌘M", t.ansi3, t.ansi3 + "1c", t.ansi3 + "55", busy || !hasHead, cx => this.runPrAction("admin-merge", cx))))
      .child(div().flex_1())
      .child(btn("gh-act-close", "Close", "⌘C", t.ansi1, t.ansi1 + "18", t.ansi1 + "55", busy, cx => this.runPrAction("close", cx)));
  }

  renderDetail(t, bare, cx) {
    const pr = this.selected;
    const d = this.detail;
    const prId = prKey(pr);
    const items = [];

    if (d) {
      const ciState = d.commits?.nodes?.[0]?.commit?.statusCheckRollup?.state ?? pr.ciState;
      const summaryShape = { ...pr, ...d, ciState };

      items.push(
        v_flex().id(`det-head-${prId}`).flex_none().p(10).gap(6).rounded(8).bg(t.surface).border_1().border_color(t.border)
          .child(div().text_size(13.5).font_semibold().text_color(t.foreground).child(d.title))
          .child(h_flex().gap(5).flex_wrap().items_center()
            .child(pill(d.isDraft ? "Draft" : "Open", d.isDraft ? t.muted : t.ansi2, (d.isDraft ? t.raised : t.ansi2 + "22")))
            .children(this.renderStatusPills(summaryShape, t))
            .child(div().text_size(11).text_color(t.ansi2).child(`+${d.additions}`))
            .child(div().text_size(11).text_color(t.ansi1).child(`−${d.deletions}`))
            .child(div().text_size(11).text_color(t.dim).child(`${d.changedFiles}f`)))
          .child(h_flex().gap(5).items_center().text_size(11).text_color(t.dim)
            .child(div().font_family(settings().font_family ?? "JetBrains Mono").text_color(t.accent).truncate().child(d.headRefName))
            .child("→")
            .child(div().font_family(settings().font_family ?? "JetBrains Mono").text_color(t.muted).truncate().child(d.baseRefName)))
          .when((d.labels?.nodes?.length ?? 0) > 0, el => el.child(
            h_flex().gap(4).flex_wrap().children(d.labels.nodes.map(l =>
              pill(l.name, t.foreground, `#${l.color}33`, `#${l.color}88`)
            ))
          ))
      );

      if (d.body?.trim()) {
        items.push(
          v_flex().id(`det-body-${prId}`).flex_none().p(10).gap(6).rounded(8).bg(t.surface).border_1().border_color(t.border)
            .child(h_flex().gap(6).items_center()
              .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(`@${d.author?.login ?? "author"}`))
              .child(div().text_size(10.5).text_color(t.dim).child(`opened ${relTime(d.createdAt)}`)))
            .child(div().text_size(12).text_color(t.foreground)
              .child(TextView.markdown(`pr-desc-${prId}`, d.body.trim()).selectable(true)))
        );
      }

      const nodes = d.timelineItems?.nodes ?? [];
      nodes.forEach((item, idx) => {
        if (!item) return;
        if (item.__typename === "PullRequestCommit" && item.commit) {
          const c = item.commit;
          items.push(
            h_flex().id(`tl-c-${prId}-${idx}`).flex_none().px(8).py(3).gap(6).items_center()
              .child(div().size(5).rounded(3).flex_none().bg(t.dim))
              .child(div().text_size(10.5).font_family(settings().font_family ?? "JetBrains Mono").text_color(t.accent).flex_none().child(c.abbreviatedOid))
              .child(div().text_size(11.5).text_color(t.muted).truncate().flex_1().child(c.messageHeadline || ""))
              .child(div().text_size(10).text_color(t.dim).flex_none().child(relTime(c.committedDate)))
          );
        } else if (item.__typename === "IssueComment") {
          items.push(
            v_flex().id(`tl-ic-${prId}-${idx}`).flex_none().p(10).gap(6).rounded(8).bg(t.surface).border_1().border_color(t.border)
              .child(h_flex().gap(6).items_center()
                .child(div().text_size(11.5).font_semibold().text_color(t.foreground).child(`@${item.author?.login ?? "ghost"}`))
                .child(div().flex_1())
                .child(div().text_size(10.5).text_color(t.dim).child(relTime(item.createdAt))))
              .child(div().text_size(12).text_color(t.foreground)
                .child(TextView.markdown(`ic-body-${prId}-${idx}`, (item.body || "").trim()).selectable(true)))
          );
        } else if (item.__typename === "PullRequestReview") {
          const card = this.renderReviewCard(item, idx, t, prId);
          if (card) items.push(card);
        } else if (item.__typename === "ReviewRequestedEvent") {
          const who = item.requestedReviewer?.login ?? item.requestedReviewer?.name ?? "reviewer";
          items.push(
            h_flex().id(`tl-rr-${prId}-${idx}`).flex_none().px(8).py(2).gap(6).items_center().text_size(11).text_color(t.dim)
              .child(div().truncate().flex_1().child(`@${item.actor?.login ?? "someone"} requested review from ${who}`))
              .child(div().flex_none().child(relTime(item.createdAt)))
          );
        } else if (item.__typename === "ReadyForReviewEvent" || item.__typename === "ConvertToDraftEvent") {
          const label = item.__typename === "ReadyForReviewEvent" ? "marked ready for review" : "converted to draft";
          items.push(
            h_flex().id(`tl-st-${prId}-${idx}`).flex_none().px(8).py(2).gap(6).items_center().text_size(11).text_color(t.dim)
              .child(div().truncate().flex_1().child(`@${item.actor?.login ?? "someone"} ${label}`))
              .child(div().flex_none().child(relTime(item.createdAt)))
          );
        }
      });

      items.push(this.renderChecksBox(d, t));
      items.push(div().id(`gh-bottom-${prId}`).h(4).flex_none());

      if (this.scrollBottomPending > 0) {
        this.scrollBottomPending--;
        this.detailScroll.scroll_to_item(items.length - 1);
      }
    } else if (this.detailLoading) {
      items.push(div().p(12).text_size(12).text_color(t.dim).child("Loading pull request…"));
    }

    const canComment = Boolean(this.prCommentText.trim() && !this.commentBusy);

    return v_flex().size_full().min_h(0)
      .on_mouse_down("left", () => { if (!this.typing) this.handle.focus(); })
      .child(h_flex().h(bare ? 32 : 42).flex_none().px(10).gap(5).items_center()
        .when(!bare, el => el.border_b(1).border_color(t.border))
        .child(h_flex().id("gh-back").h(24).px(6).gap(4).items_center().rounded(6).cursor_pointer().flex_none()
          .text_size(12).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.backToList(cx))
          .child("←")
          .child(div().text_size(10).text_color(t.dim).child("Esc")))
        .child(div().text_size(12).font_semibold().text_color(t.foreground).truncate().flex_1().min_w(0).child(`${pr.name} #${pr.number}`))
        .child(h_flex().id("gh-open-diff").h(24).px(7).gap(4).items_center().rounded(6).cursor_pointer().flex_none()
          .text_size(11).bg(t.raised).border_1().border_color(t.border).text_color(t.foreground)
          .hover(s => s.bg(t.hover).border_color(t.accent))
          .on_click((_e, cx) => this.openDiff(cx))
          .child("Diff")
          .when((d?.changedFiles ?? pr.changedFiles) > 0, el => el.child(div().text_size(10).text_color(t.dim).child(String(d?.changedFiles ?? pr.changedFiles))))
          .child(div().text_size(9.5).text_color(t.dim).child("⌘D")))
        .child(h_flex().id("gh-open-ext").h(24).px(7).gap(4).items_center().rounded(6).cursor_pointer().flex_none()
          .text_size(11).bg(t.raised).border_1().border_color(t.border).text_color(t.foreground)
          .hover(s => s.bg(t.hover).border_color(t.accent))
          .on_click(() => openExternal(d?.url || pr.url))
          .child("Open")
          .child(div().text_size(10).text_color(t.dim).child("↗"))
          .child(div().text_size(9.5).text_color(t.dim).child("⌘O")))
        .when(this.detailLoading, el => el.child(svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.muted).spin(900)))
        .child(div().id("gh-detail-refresh").size(24).flex_none().flex().items_center().justify_center().rounded(6).cursor_pointer()
          .text_size(13).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.loadDetail(pr, cx)).child("↻")))
      .when(Boolean(this.detailError), el => el.child(div().px(12).py(6).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").border_b(1).border_color(t.border).child(this.detailError)))
      .child(div().flex_1().min_h(0).relative()
        .child(v_flex().id("gh-detail-scroll").absolute().inset_0().overflow_y_scroll().track_scroll(this.detailScroll).p(8).gap(8)
          .children(items))
        .child(Scrollbar.vertical("gh-detail-scroll").absolute().inset_0()))
      .when(Boolean(this.actionError || this.commentError), el => el.child(div().px(10).py(4).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").child(this.actionError || this.commentError)))
      .child(this.renderActionBar(pr, d, t, cx))
      .child(h_flex().flex_none().p(8).gap(6).items_end().border_t(1).border_color(t.border).bg(t.surface)
        .child(div().id("gh-pr-comment-box").flex_1().min_w(0).px(8).py(5).rounded(7)
          .bg(t.background).border_1().border_color(this.typing ? t.accent : t.border).cursor_text()
          .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .child(Textarea.new(this.prCommentState).w_full().text_size(12).text_color(t.foreground)))
        .child(h_flex().id("gh-pr-comment-send").h(30).px(10).gap(4).items_center().rounded(7)
          .bg(canComment ? t.solid : t.raised).text_color(canComment ? t.solid_foreground : t.dim).text_size(11.5)
          .when(canComment, e => e.cursor_pointer())
          .on_click((_e, cx) => this.submitPrComment(cx))
          .child(this.commentBusy ? "…" : "Comment")
          .child(div().text_size(9.5).text_color(canComment ? t.solid_foreground : t.dim).opacity(0.6).child("⌘↵"))));
  }

  renderDiff(t, bare, cx) {
    const pr = this.selected;
    const mono = settings().font_family ?? "JetBrains Mono";
    const file = this.diffFiles.find(f => f.filename === this.activeFile) ?? this.diffFiles[0] ?? null;
    const totalAdd = this.diffFiles.reduce((n, f) => n + f.additions, 0);
    const totalDel = this.diffFiles.reduce((n, f) => n + f.deletions, 0);
    const pendingComments = this.getPendingComments(pr);
    const own = this.isOwnPr(pr, this.detail);

    const pendingByFile = new Map();
    for (const c of pendingComments) {
      pendingByFile.set(c.path, (pendingByFile.get(c.path) ?? 0) + 1);
    }

    const canCommentReview = Boolean((this.reviewBodyText.trim() || pendingComments.length > 0) && !this.reviewBusy);
    const canApprove = !this.reviewBusy && !own;
    const canInlineAdd = Boolean(this.inlineCommentText.trim());

    const diffElements = [];
    if (file) {
      if (!file.hasPatch) {
        diffElements.push(div().p(12).text_size(11.5).text_color(t.dim).child("Binary file or patch too large to display inline."));
      } else {
        for (const row of file.rows) {
          const lineNum = row.newLine ?? row.oldLine;
          const side = row.kind === "-" ? "LEFT" : "RIGHT";
          const clickable = row.kind === "+" || row.kind === " " || row.kind === "-";
          const isTarget = clickable && this.inlineTarget?.path === file.filename && this.inlineTarget?.line === lineNum && this.inlineTarget?.side === side;
          const rowComments = clickable
            ? pendingComments.filter(c => c.path === file.filename && c.line === lineNum && c.side === side)
            : [];

          if (row.kind === "@") {
            diffElements.push(
              div().id(`dh-${file.filename}-${row.index}`).w_full().px(10).py(3).flex_none()
                .bg(t.raised).text_color(t.dim).font_family(mono).text_size(11).truncate().child(row.text)
            );
          } else {
            diffElements.push(
              h_flex().id(`dl-${file.filename}-${row.index}`).w_full().min_h(19).px(6).gap(6).flex_none().items_start()
                .font_family(mono).text_size(11)
                .when(row.kind === "+", e => e.bg(t.ansi2 + "18"))
                .when(row.kind === "-", e => e.bg(t.ansi1 + "18"))
                .when(isTarget, e => e.bg(t.selected))
                .when(clickable, e => e.cursor_pointer().hover(s => s.bg(t.hover)).on_click((_e, cx) => this.openInlineComposer(file.filename, lineNum, side, cx)))
                .child(div().w(30).flex_none().text_right().text_color(t.dim).child(row.oldLine != null ? String(row.oldLine) : ""))
                .child(div().w(30).flex_none().text_right().text_color(t.dim).child(row.newLine != null ? String(row.newLine) : ""))
                .child(div().w(10).flex_none().text_color(row.kind === "+" ? t.ansi2 : row.kind === "-" ? t.ansi1 : t.dim).child(row.kind))
                .child(div().flex_1().min_w(0).text_color(t.foreground).child(row.text))
            );
          }

          for (const pc of rowComments) {
            diffElements.push(
              h_flex().id(`pc-${pc.id}`).mx(8).my(3).p(7).gap(6).rounded(6).flex_none().items_start()
                .bg(t.surface).border_1().border_color(t.accent)
                .child(v_flex().flex_1().min_w(0).gap(2)
                  .child(div().text_size(10).text_color(t.accent).child(`Pending comment · L${pc.line}`))
                  .child(div().text_size(11.5).text_color(t.foreground).child(pc.body)))
                .child(div().id(`pc-rm-${pc.id}`).px(4).py(1).rounded(4).cursor_pointer().text_size(11).text_color(t.dim)
                  .hover(s => s.bg(t.hover).text_color(t.ansi1))
                  .on_click((_e, cx) => this.removePendingComment(pc.id, cx)).child("×"))
            );
          }

          if (isTarget) {
            const locText = `${file.filename}:${lineNum}`;
            const locCopyId = `copy-loc-${file.filename}-${lineNum}`;
            diffElements.push(
              v_flex().id(`ic-box-${file.filename}-${lineNum}`).mx(8).my(4).p(8).gap(6).rounded(7).flex_none()
                .bg(t.surface).border_1().border_color(t.accent)
                .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
                .child(h_flex().gap(6).items_center()
                  .child(div().text_size(10.5).font_family(mono).text_color(t.accent).truncate().flex_1().child(locText))
                  .child(div().id(locCopyId).px(6).py(1).rounded(4).cursor_pointer().text_size(10.5)
                    .bg(t.raised).border_1().border_color(t.border)
                    .text_color(this.copiedKey === locCopyId ? t.ansi2 : t.muted)
                    .hover(s => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.copyText(locCopyId, locText, cx))
                    .child(this.copiedKey === locCopyId ? "✓ Copied" : "⧉ Copy ref")))
                .child(div().px(7).py(5).rounded(6).bg(t.background).border_1().border_color(t.border).cursor_text()
                  .child(Textarea.new(this.inlineCommentState).w_full().text_size(12).text_color(t.foreground)))
                .child(h_flex().gap(6).justify_end()
                  .child(div().id("ic-cancel").px(8).py(3).rounded(5).cursor_pointer().text_size(11).text_color(t.muted)
                    .hover(s => s.bg(t.hover).text_color(t.foreground))
                    .on_click((_e, cx) => this.closeInlineComposer(cx)).child("Cancel"))
                  .child(h_flex().id("ic-add").px(9).py(3).gap(4).items_center().rounded(5).text_size(11)
                    .bg(canInlineAdd && !this.reviewBusy ? t.solid : t.raised).text_color(canInlineAdd && !this.reviewBusy ? t.solid_foreground : t.dim)
                    .when(canInlineAdd && !this.reviewBusy, e => e.cursor_pointer())
                    .on_click((_e, cx) => own ? this.submitSingleInlineComment(cx) : this.addPendingInlineComment(cx))
                    .child(own ? (this.reviewBusy ? "…" : "Comment") : "Add to review")
                    .child(div().text_size(9.5).opacity(0.6).child("⌘↵"))))
            );
          }
        }
        if (file.truncated) {
          diffElements.push(
            div().id("gh-diff-trunc").m(8).p(8).rounded(6).bg(t.raised).text_size(11).text_color(t.muted).cursor_pointer()
              .hover(s => s.bg(t.hover).text_color(t.foreground))
              .on_click(() => openExternal(`${pr.url}/files`))
              .child(`Showing first ${MAX_DIFF_ROWS} lines of diff — view full file on GitHub ↗`)
          );
        }
      }
    }

    return v_flex().size_full().min_h(0)
      .on_mouse_down("left", () => { if (!this.typing) this.handle.focus(); })
      .child(h_flex().h(bare ? 32 : 42).flex_none().px(10).gap(5).items_center()
        .when(!bare, el => el.border_b(1).border_color(t.border))
        .child(h_flex().id("gh-diff-back").h(24).px(6).gap(4).items_center().rounded(6).cursor_pointer()
          .text_size(12).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.backFromDiff(cx))
          .child("←")
          .child(div().text_size(10).text_color(t.dim).child("Esc")))
        .child(div().text_size(12).font_semibold().text_color(t.foreground).truncate().flex_1().min_w(0).child(`Diff · #${pr.number}`))
        .child(div().text_size(11).flex_none().text_color(t.ansi2).child(`+${totalAdd}`))
        .child(div().text_size(11).flex_none().text_color(t.ansi1).child(`−${totalDel}`))
        .child(h_flex().id("gh-diff-ext").h(24).px(7).gap(4).items_center().rounded(6).cursor_pointer().flex_none()
          .text_size(11).bg(t.raised).border_1().border_color(t.border).text_color(t.foreground)
          .hover(s => s.bg(t.hover).border_color(t.accent))
          .on_click(() => openExternal(`${this.detail?.url || pr.url}/files`))
          .child("Open")
          .child(div().text_size(10).text_color(t.dim).child("↗"))
          .child(div().text_size(9.5).text_color(t.dim).child("⌘O")))
        .when(this.diffLoading, el => el.child(svg("mods/workspace-chrome/spinner.svg").size(12).flex_none().text_color(t.muted).spin(900)))
        .child(div().id("gh-diff-refresh").size(24).flex_none().flex().items_center().justify_center().rounded(6).cursor_pointer()
          .text_size(13).text_color(t.muted).hover(s => s.bg(t.hover).text_color(t.foreground))
          .on_click((_e, cx) => this.loadDiff(pr, cx)).child("↻")))
      .when(Boolean(this.diffError), el => el.child(div().px(12).py(6).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").border_b(1).border_color(t.border).child(this.diffError)))
      .child(div().flex_none().h(Math.min(156, Math.max(40, this.diffFiles.length * 26 + 10))).relative().border_b(1).border_color(t.border)
        .child(v_flex().id("gh-diff-files").absolute().inset_0().overflow_y_scroll().p(4).gap(1)
          .children(this.diffFiles.map(f => {
            const parts = f.filename.split("/");
            const base = parts.pop();
            const dir = parts.length ? parts.join("/") + "/" : "";
            const st = fileStatusLetter(f.status);
            const stCol = st === "A" ? t.ansi2 : st === "D" ? t.ansi1 : st === "R" ? t.ansi4 : t.ansi3;
            const active = file?.filename === f.filename;
            const pCount = pendingByFile.get(f.filename) ?? 0;
            const copyId = `copy-f-${f.filename}`;
            return h_flex().id(`df-${f.filename}`).h(25).flex_none().px(6).gap(5).items_center().rounded(6).cursor_pointer()
              .when(active, e => e.bg(t.selected))
              .hover(s => s.bg(t.hover))
              .on_click((_e, cx) => { this.activeFile = f.filename; this.inlineTarget = null; cx.notify(); })
              .child(div().w(12).text_size(10.5).font_semibold().text_color(stCol).child(st))
              .child(h_flex().flex_1().min_w(0).text_size(11.5)
                .when(Boolean(dir), e => e.child(div().text_color(t.dim).truncate().child(dir)))
                .child(div().text_color(t.foreground).flex_none().child(base)))
              .when(pCount > 0, e => e.child(pill(String(pCount), t.accent, t.accent + "22")))
              .when(f.additions > 0, e => e.child(div().text_size(10.5).text_color(t.ansi2).child(`+${f.additions}`)))
              .when(f.deletions > 0, e => e.child(div().text_size(10.5).text_color(t.ansi1).child(`−${f.deletions}`)))
              .child(div().id(copyId).px(4).py(1).rounded(4).cursor_pointer().text_size(10.5)
                .text_color(this.copiedKey === copyId ? t.ansi2 : t.dim)
                .hover(s => s.bg(t.raised).text_color(t.foreground))
                .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
                .on_click((_e, cx) => { cx.stop_propagation(); this.copyText(copyId, f.filename, cx); })
                .child(this.copiedKey === copyId ? "✓" : "⧉"));
          }))
          .when(!this.diffFiles.length, el => el.child(div().p(8).text_size(11.5).text_color(t.dim).child(this.diffLoading ? "Loading diff…" : "No changed files"))))
        .child(Scrollbar.vertical("gh-diff-files").absolute().inset_0()))
      .when(Boolean(file), el => el.child(
        h_flex().h(28).flex_none().px(10).gap(6).items_center().bg(t.surface).border_b(1).border_color(t.border)
          .child(div().text_size(11).font_family(mono).text_color(t.foreground).truncate().flex_1().child(file.filename))
          .child(div().id("gh-copy-active-path").px(6).py(1).rounded(4).cursor_pointer().text_size(10.5)
            .bg(t.raised).border_1().border_color(t.border)
            .text_color(this.copiedKey === "active-path" ? t.ansi2 : t.muted)
            .hover(s => s.bg(t.hover).text_color(t.foreground))
            .on_click((_e, cx) => this.copyText("active-path", file.filename, cx))
            .child(this.copiedKey === "active-path" ? "✓ Copied" : "⧉ Copy path"))
      ))
      .child(div().flex_1().min_h(0).relative()
        .child(v_flex().id("gh-diff-body").absolute().inset_0().overflow_y_scroll().track_scroll(this.diffScroll).py(4)
          .children(diffElements))
        .child(Scrollbar.vertical("gh-diff-body").absolute().inset_0()))
      .when(Boolean(this.reviewError), el => el.child(div().px(10).py(4).text_size(11).text_color(t.ansi1).bg(t.ansi1 + "14").child(this.reviewError)))
      .child(v_flex().flex_none().p(8).gap(6).border_t(1).border_color(t.border).bg(t.surface)
        .child(div().id("gh-rev-summary").h(28).px(8).flex().items_center().rounded(6)
          .bg(t.background).border_1().border_color(this.typing ? t.accent : t.border).cursor_text()
          .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .child(Input.new(this.reviewBodyState).w_full().text_size(11.5).text_color(t.foreground)))
        .child(h_flex().gap(5).items_center()
          .when(pendingComments.length > 0, e => e.child(pill(`${pendingComments.length} inline`, t.accent, t.accent + "22")))
          .child(div().flex_1())
          .child(div().id("gh-rev-comment").h(26).px(8).flex().items_center().rounded(6).text_size(11)
            .bg((own ? Boolean(this.reviewBodyText.trim() && !this.reviewBusy) : canCommentReview) ? t.raised : t.background).border_1().border_color(t.border)
            .text_color((own ? Boolean(this.reviewBodyText.trim() && !this.reviewBusy) : canCommentReview) ? t.foreground : t.dim)
            .when(own ? Boolean(this.reviewBodyText.trim() && !this.reviewBusy) : canCommentReview, e => e.cursor_pointer().hover(s => s.bg(t.hover)))
            .on_click((_e, cx) => own ? this.submitDiffSinglePrComment(cx) : this.submitReview("COMMENT", cx))
            .child(this.reviewBusy ? "…" : "Comment"))
          .when(!own, el => el.child(div().id("gh-rev-approve").h(26).px(8).flex().items_center().rounded(6).text_size(11)
            .bg(canApprove ? t.ansi2 + "22" : t.background).border_1().border_color(canApprove ? t.ansi2 + "66" : t.border)
            .text_color(canApprove ? t.ansi2 : t.dim)
            .when(canApprove, e => e.cursor_pointer().hover(s => s.bg(t.ansi2 + "33")))
            .on_click((_e, cx) => this.submitReview("APPROVE", cx))
            .child("Approve")))
          .when(!own, el => el.child(div().id("gh-rev-req").h(26).px(8).flex().items_center().rounded(6).text_size(11)
            .bg(canCommentReview ? t.ansi1 + "22" : t.background).border_1().border_color(canCommentReview ? t.ansi1 + "66" : t.border)
            .text_color(canCommentReview ? t.ansi1 : t.dim)
            .when(canCommentReview, e => e.cursor_pointer().hover(s => s.bg(t.ansi1 + "33")))
            .on_click((_e, cx) => this.submitReview("REQUEST_CHANGES", cx))
            .child("Changes")))));
  }

  render(cx) {
    this.syncActiveRepo(cx);
    const t = theme();
    const bare = props()?.bare === true;
    return v_flex().id("my-github").size_full().min_h(0).overflow_hidden().text_color(t.foreground).text_size(13)
      .when(!bare, el => el.rounded(10).bg(t.background).border_1().border_color(t.border))
      .track_focus(this.handle)
      .on_key_down((e, cx) => {
        const ks = e.keystroke;
        if (e.key === "escape" && this.handleEscape(cx)) {
          cx.stop_propagation();
          return;
        }
        if (ks === "cmd-enter") {
          if (this.mode === "detail" && this.prCommentText.trim()) {
            this.submitPrComment(cx);
            cx.stop_propagation();
          } else if (this.mode === "diff" && this.inlineTarget && this.inlineCommentText.trim()) {
            if (this.isOwnPr(this.selected, this.detail)) this.submitSingleInlineComment(cx);
            else this.addPendingInlineComment(cx);
            cx.stop_propagation();
          } else if (this.mode === "diff" && this.reviewBodyText.trim()) {
            if (this.isOwnPr(this.selected, this.detail)) this.submitDiffSinglePrComment(cx);
            else this.submitReview("COMMENT", cx);
            cx.stop_propagation();
          }
          return;
        }
        if (this.typing || !this.selected) return;
        if (ks === "cmd-o" && (this.mode === "detail" || this.mode === "diff")) {
          const url = this.detail?.url || this.selected.url;
          openExternal(this.mode === "diff" && url ? `${url}/files` : url);
          cx.stop_propagation();
          return;
        }
        if (this.mode !== "detail") return;
        if (ks === "cmd-d") {
          this.openDiff(cx);
          cx.stop_propagation();
        } else if (ks === "cmd-m" && !(this.detail ? this.detail.isDraft : this.selected.isDraft) && this.detail?.headRefOid && !this.actionBusy) {
          this.runPrAction("merge", cx);
          cx.stop_propagation();
        } else if (ks === "cmd-shift-m" && !(this.detail ? this.detail.isDraft : this.selected.isDraft) && this.detail?.headRefOid && !this.actionBusy) {
          this.runPrAction("admin-merge", cx);
          cx.stop_propagation();
        } else if (ks === "cmd-c" && !this.actionBusy) {
          this.runPrAction("close", cx);
          cx.stop_propagation();
        }
      })
      .child(
        this.mode === "diff" && this.selected ? this.renderDiff(t, bare, cx)
          : this.mode === "detail" && this.selected ? this.renderDetail(t, bare, cx)
          : this.renderList(t, bare, cx)
      );
  }
}
