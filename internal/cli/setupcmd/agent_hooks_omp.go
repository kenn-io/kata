package setupcmd

import (
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/agenthook"
)

const ompAgentHookMetadataPrefix = "// kata-native-omp "

// ompExtensionHost generates kata-omp.js rather than kata.js so a
// PI_CODING_AGENT_DIR shared with Pi holds both adapters; each adapter ignores
// the other host.
var ompExtensionHost = extensionAgentHookHost{
	product: "oh-my-pi", format: "kata-omp", prefix: ompAgentHookMetadataPrefix, projectDir: ".omp", filename: "kata-omp.js",
	userRoot: ompAgentHookUserRoot,
	warnings: []string{"Restart oh-my-pi after installation; offline status reports configured files, not runtime loading.", "Attention ends when oh-my-pi exits gracefully, and /new or /resume keep the first session's attention; crashes need launcher cleanup."},
	code:     ompAgentHookJS,
}

// ompAgentHookUserRoot resolves omp's profile-aware agent directory, including
// PI_CONFIG_DIR, OMP_PROFILE, PI_PROFILE and PI_CODING_AGENT_DIR, from the
// user's home directory.
func ompAgentHookUserRoot(string) (string, error) {
	// Kit resolves a relative override against this process's cwd, while omp
	// resolves it against its own launch directory.
	if override := os.Getenv("PI_CODING_AGENT_DIR"); override != "" && !filepath.IsAbs(override) {
		return "", fmt.Errorf("PI_CODING_AGENT_DIR must resolve to an absolute path")
	}
	path, err := agenthook.ConfigPath(agenthook.AgentOmp)
	if err != nil {
		return "", err
	}
	// Kit's omp extension lives at <agent dir>/extensions/<file>.
	return filepath.Dir(filepath.Dir(path)), nil
}

func planOmpAgentHooks(opts nativeAgentHookOptions, remove bool) (nativeAgentHookPlan, error) {
	return planExtensionAgentHooks(ompExtensionHost, opts, remove)
}

func parseOmpAgentHookMetadata(data []byte) (extensionAgentHookMetadata, error) {
	return parseExtensionAgentHookMetadata(ompExtensionHost, data)
}

const ompAgentHookJS = `import path from "node:path";

// Shared by every omp session in the process, including in-process subagents
// and extension reloads, so user and project installations act once.
const registryKey = Symbol.for("kata.omp.native.v1");
const registry = globalThis[registryKey] ||= { scopes: new Map(), host: null };

export default function kataHooks(omp) {
  // Pi also loads extensions from a shared PI_CODING_AGENT_DIR but has no zod
  // on its host API; its own Kata adapter owns that host.
  if (!omp.zod) return;
  const key = options.scope + ":" + options.workspace;
  registry.scopes.set(key, options);
  // The most specific loaded installation enabling a capability acts for it.
  function selected(ctx, capability) {
    const cwd = path.resolve(ctx.cwd);
    let winner, winnerKey;
    for (const [candidateKey, candidate] of registry.scopes) {
      if (!candidate[capability]) continue;
      if (candidate.scope === "project") {
        const relative = path.relative(candidate.workspace, cwd);
        if (relative === "" || (!relative.startsWith(".." + path.sep) && relative !== ".." && !path.isAbsolute(relative))) {
          if (!winner || winner.scope !== "project" || candidate.workspace.length > winner.workspace.length) {
            winner = candidate;
            winnerKey = candidateKey;
          }
        }
      } else if (!winner) {
        winner = candidate;
        winnerKey = candidateKey;
      }
    }
    return winnerKey === key;
  }
  // omp gives session_shutdown handlers about two seconds, so the end request
  // must finish sooner than the ten seconds other calls get.
  async function run(args, cwd, timeout = 10000) {
    const result = await omp.exec(options.executable, args, { cwd, timeout });
    if (result.code !== 0 || result.killed) throw new Error("command failed");
    return result.stdout;
  }
  async function attention(mode, host) {
    try {
      await run(["agent-hook", "attention-native", "omp", mode, "--session", host.id, "--host-pid", String(process.pid),
        "--ref", host.ref, "--workspace", host.cwd], host.cwd, mode === "end" ? 1800 : 10000);
      return true;
    } catch { return false; /* Attention is best effort and never emits model context. */ }
  }
  async function daemonAddress(host) {
    try {
      const route = JSON.parse(await run(["--json", "--workspace", host.cwd, "daemon", "locate"], host.cwd));
      const address = route.request_base_url || route.address;
      return typeof address === "string" ? address : "";
    } catch { return ""; /* An unknown daemon never matches another session. */ }
  }
  // The workspace still chooses the project for a bare ref.
  const attentionIdentity = (host, daemon) => JSON.stringify({ ref: host.ref, daemon, cwd: host.cwd });
  if (options.attention) {
    // The first main session in the process owns attention until a graceful
    // exit; /new and /resume keep the process. Hosts that run several main
    // sessions in one process (ACP, SDK) share that single claim.
    omp.on("session_start", async (_event, ctx) => {
      if (ctx.agent?.kind === "sub" || registry.host || !selected(ctx, "attention")) return;
      const id = ctx.sessionManager.getSessionId();
      const ref = (process.env.KATA_REF || "").trim();
      // Mirrors attentionRef: the CLI ignores these refs, so skip the daemon lookup.
      if (typeof id !== "string" || !id || !ref || ref.startsWith("-")) return;
      const host = { key, id, cwd: path.resolve(ctx.cwd), ref, startAttempted: false, ended: false };
      registry.host = host;
      host.pending = (async () => {
        // A nested session tracking its live parent's issue leaves attention
        // to the parent. Only an inherited marker can make it skip.
        const daemon = process.env.KATA_ATTENTION_HOST ? await daemonAddress(host) : "";
        if (daemon && kataAttentionHostSkip(attentionIdentity(host, daemon))) return;
        // A lost start response still needs its end.
        host.startAttempted = true;
        if (!(await attention("start", host))) return;
        // The start can start a stopped daemon or replace an older one.
        const started = await daemonAddress(host);
        if (started && !host.ended) {
          host.identity = attentionIdentity(host, started);
          kataAttentionHostClaim(host.identity);
        }
      })();
      await host.pending;
    });
    omp.on("session_shutdown", async (_event, ctx) => {
      const host = registry.host;
      if (ctx.agent?.kind === "sub" || !host || host.key !== key) return;
      await host.pending;
      if (!host.startAttempted || host.ended) return;
      host.ended = true;
      if (await attention("end", host) && host.identity) kataAttentionHostRelease(host.identity);
    });
  }
  if (options.contract) omp.on("before_agent_start", async (event, ctx) => {
    if (ctx.agent?.kind === "sub" || !Array.isArray(event.systemPrompt) || !selected(ctx, "contract")) return;
    function unavailable(kind) {
      ctx.ui?.notify("Kata " + kind + " context unavailable; refresh on the next prompt.", "warning");
      return "Kata " + kind + " context is unavailable for this prompt.";
    }
    // A relative source resolves against the install workspace, but the
    // contract gate checks the session directory named by --workspace.
    const args = ["agent-contract-hook"];
    if (options.sourceSet) args.push("--source", options.source);
    args.push("--workspace", path.resolve(ctx.cwd));
    const sourceCwd = options.scope === "project" && options.sourceSet && !path.isAbsolute(options.source)
      ? options.workspace : ctx.cwd;
    function parseContract(stdout) {
      const text = JSON.parse(stdout)?.hookSpecificOutput?.additionalContext;
      if (typeof text !== "string") throw new Error("invalid contract response");
      return text;
    }
    let contract;
    try {
      contract = parseContract(await run(args, sourceCwd));
    } catch { /* A failed source read precedes workspace discovery. */ }
    const recipient = process.env.KATA_INBOX_USER;
    if (!contract) {
      if (!options.sourceSet || (contract === "" && !recipient)) return;
      // An empty or unreadable custom prompt cannot confirm membership.
      // Check the session directory before reporting errors or reading inbox.
      try {
        if (!parseContract(await run(["agent-contract-hook"], ctx.cwd))) return;
      } catch { return; }
      contract ??= unavailable("contract");
    }
    const inbox = recipient ? await run(["inbox", "--context", "--for", recipient], ctx.cwd).catch(() => unavailable("inbox")) : "";
    const managed = [["kata_contract", contract], ["kata_inbox", inbox]].filter(([, text]) => text)
      .map(([name, text]) => "<" + name + ">\n" + text + "\n</" + name + ">");
    // omp chains the returned prompt through later extensions. Returning
    // nothing outside a Kata workspace keeps the base prompt untouched.
    if (managed.length) return { systemPrompt: [...event.systemPrompt, ...managed] };
  });
}
`
