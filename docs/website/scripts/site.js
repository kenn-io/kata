const repoApi = "https://api.github.com/repos/kenn-io/kata";
const cacheMaxAgeMs = 60 * 60 * 1000;

function installLightboxes() {
  const dialog = document.querySelector("[data-lightbox-dialog]");
  if (!(dialog instanceof HTMLDialogElement)) return;

  const image = dialog.querySelector("img");
  const title = dialog.querySelector("[data-lightbox-title]");
  const close = dialog.querySelector("[data-lightbox-close]");
  let trigger = null;

  for (const link of document.querySelectorAll("a[data-lightbox]")) {
    link.addEventListener("click", (event) => {
      if (!(image instanceof HTMLImageElement)) return;
      event.preventDefault();
      trigger = link;
      const source = link.getAttribute("href");
      const preview = link.querySelector("img");
      if (!source || !(preview instanceof HTMLImageElement)) return;
      image.src = source;
      image.alt = preview.alt;
      if (title) title.textContent = preview.alt;
      dialog.showModal();
      if (close instanceof HTMLElement) close.focus();
    });
  }

  close?.addEventListener("click", () => dialog.close());
  dialog.addEventListener("click", (event) => {
    if (event.target === dialog) dialog.close();
  });
  dialog.addEventListener("close", () => {
    if (image instanceof HTMLImageElement) image.removeAttribute("src");
    if (trigger instanceof HTMLElement) trigger.focus();
  });
}

function installCopyButtons() {
  const status = document.querySelector("[data-install-status]");
  if (!(status instanceof HTMLElement)) return;

  let resetTimer;
  for (const root of document.querySelectorAll("[data-install-command]")) {
    const button = root.querySelector("[data-install-copy]");
    const command = root instanceof HTMLElement ? root.dataset.command : undefined;
    if (!(button instanceof HTMLButtonElement) || !command) continue;

    button.addEventListener("click", async () => {
      clearTimeout(resetTimer);
      try {
        await navigator.clipboard.writeText(command);
        status.textContent = "Copied";
        resetTimer = setTimeout(() => {
          status.textContent = "";
        }, 2000);
      } catch {
        status.textContent = "Copy failed — select the command text instead";
      }
    });
  }
}

function readCache(key, now) {
  try {
    const raw = localStorage.getItem(key);
    if (!raw) return null;
    const entry = JSON.parse(raw);
    if (now - entry.at > cacheMaxAgeMs) return null;
    return entry.value;
  } catch {
    return null;
  }
}

function writeCache(key, value, now) {
  try {
    localStorage.setItem(key, JSON.stringify({ at: now, value }));
  } catch {
    // Storage can be unavailable (private browsing); facts refetch next visit.
  }
}

async function cachedJson(key, url) {
  const now = Date.now();
  const cached = readCache(key, now);
  if (cached !== null) return cached;
  const response = await fetch(url, { headers: { Accept: "application/vnd.github+json" } });
  if (!response.ok) return null;
  const value = await response.json();
  writeCache(key, value, now);
  return value;
}

function setFact(name, text) {
  const fact = document.querySelector(`[data-fact="${name}"]`);
  if (!(fact instanceof HTMLElement)) return;
  const label = fact.querySelector("[data-fact-text]");
  if (!label) return;
  label.textContent = text;
  fact.hidden = false;
  const row = document.querySelector("[data-facts]");
  if (row instanceof HTMLElement) row.hidden = false;
}

function formatCount(count) {
  if (count < 1000) return String(count);
  const thousands = count / 1000;
  const rounded = thousands >= 10 ? Math.round(thousands) : Math.round(thousands * 10) / 10;
  return `${rounded}k`;
}

async function installRepoFacts() {
  if (!document.querySelector("[data-facts]")) return;
  const [repo, release] = await Promise.all([
    cachedJson("kata:repo", repoApi),
    cachedJson("kata:release", `${repoApi}/releases/latest`),
  ]);
  if (repo) {
    setFact("stars", formatCount(repo.stargazers_count));
    setFact("forks", formatCount(repo.forks_count));
  }
  if (release) setFact("version", release.tag_name);
}

async function fetchMarkdown(source) {
  const response = await fetch(source, {
    headers: { Accept: "text/markdown, text/plain;q=0.9" },
  });
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  return response.text();
}

function writeMarkdownToClipboard(markdownPromise) {
  const clipboard = navigator.clipboard;
  if (!clipboard) {
    return Promise.reject(new Error("Clipboard API unavailable"));
  }
  if (
    typeof clipboard.write === "function" &&
    typeof globalThis.ClipboardItem === "function"
  ) {
    const blobPromise = markdownPromise.then(
      (text) => new Blob([text], { type: "text/plain" }),
    );
    blobPromise.catch(() => {});
    try {
      return clipboard.write([
        new globalThis.ClipboardItem({ "text/plain": blobPromise }),
      ]);
    } catch {
      // Fall back to writeText when ClipboardItem rejects Promise-valued items.
    }
  }
  if (typeof clipboard.writeText === "function") {
    return markdownPromise.then((text) => clipboard.writeText(text));
  }
  return Promise.reject(new Error("Clipboard write unavailable"));
}

function installMarkdownCopyButtons() {
  for (const button of document.querySelectorAll("[data-copy-markdown]")) {
    if (!(button instanceof HTMLButtonElement)) continue;
    const defaultLabel = button.textContent?.trim() || "Copy Markdown";
    let resetTimer;
    button.addEventListener("click", async () => {
      const source = button.dataset.copyMarkdown;
      if (!source) return;
      const markdownPromise = fetchMarkdown(source);
      markdownPromise.catch(() => {});
      clearTimeout(resetTimer);
      try {
        const writePromise = writeMarkdownToClipboard(markdownPromise);
        button.disabled = true;
        await Promise.all([markdownPromise, writePromise]);
        button.textContent = "Copied";
      } catch {
        button.textContent = "Copy failed";
      } finally {
        button.disabled = false;
        resetTimer = setTimeout(() => {
          button.textContent = defaultLabel;
        }, 2000);
      }
    });
  }
}

installLightboxes();
installCopyButtons();
installMarkdownCopyButtons();
installRepoFacts().catch((error) => {
  console.warn("github api unavailable, keeping the static header", error);
});
