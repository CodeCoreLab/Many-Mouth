const originals = new WeakMap<Text, string>();
// 记录本模块自己写入的文本，避免“写入 → 观察器回调 → 再转换”的重复处理。
const written = new WeakMap<Text, string>();
const SKIP = new Set(["SCRIPT", "STYLE", "NOSCRIPT", "TEXTAREA"]);
let toTraditional: ((text: string) => string) | null = null;

async function ensureConverter() {
  if (toTraditional) return toTraditional;
  // 只用 cn2t 词典（仍包含 twp 台湾正体），体积比 full 入口小。
  const module = await import("opencc-js/cn2t");
  toTraditional = module.Converter({ from: "cn", to: "twp" });
  return toTraditional;
}

function convertNode(node: Text, locale: "zh-CN" | "zh-TW") {
  const parent = node.parentElement;
  if (parent && SKIP.has(parent.tagName)) return;
  if (locale === "zh-CN") {
    const original = originals.get(node);
    if (original !== undefined && node.nodeValue !== original) {
      node.nodeValue = original;
    }
    if (original !== undefined) originals.delete(node);
    return;
  }
  if (!toTraditional) return;
  if (!originals.has(node)) originals.set(node, node.nodeValue ?? "");
  const source = originals.get(node) ?? "";
  const next = toTraditional(source);
  if (next !== node.nodeValue) {
    node.nodeValue = next;
    written.set(node, next);
  }
}

function walk(root: Node, locale: "zh-CN" | "zh-TW") {
  if (root.nodeType === Node.TEXT_NODE) {
    convertNode(root as Text, locale);
    return;
  }
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  let node = walker.nextNode();
  while (node) {
    convertNode(node as Text, locale);
    node = walker.nextNode();
  }
}

let observer: MutationObserver | null = null;
let flushFrame = 0;
const pendingTexts = new Set<Text>();
const pendingRoots = new Set<Node>();

function flushPending() {
  flushFrame = 0;
  const roots = [...pendingRoots];
  pendingRoots.clear();
  const texts = [...pendingTexts];
  pendingTexts.clear();
  for (const root of roots) walk(root, "zh-TW");
  for (const node of texts) convertNode(node, "zh-TW");
}

function scheduleFlush() {
  if (flushFrame) return;
  flushFrame = window.requestAnimationFrame(flushPending);
}

function observeTraditional() {
  observer?.disconnect();
  observer = new MutationObserver((records) => {
    for (const record of records) {
      if (
        record.type === "characterData" &&
        record.target.nodeType === Node.TEXT_NODE
      ) {
        const target = record.target as Text;
        // 本模块刚写入的值会再触发一次回调，直接跳过，避免重复转换
        if (written.get(target) === target.nodeValue) {
          written.delete(target);
          continue;
        }
        pendingTexts.add(target);
        continue;
      }
      for (const node of record.addedNodes) {
        if (node.nodeType === Node.TEXT_NODE) {
          pendingTexts.add(node as Text);
        } else if (node.nodeType === Node.ELEMENT_NODE) {
          pendingRoots.add(node);
        }
      }
    }
    if (pendingRoots.size > 0 || pendingTexts.size > 0) scheduleFlush();
  });
  observer.observe(document.body, {
    childList: true,
    subtree: true,
    characterData: true,
  });
}

export function applyLocale(locale: "zh-CN" | "zh-TW") {
  document.documentElement.lang = locale === "zh-TW" ? "zh-Hant" : "zh-CN";
  observer?.disconnect();
  observer = null;
  if (flushFrame) {
    window.cancelAnimationFrame(flushFrame);
    flushFrame = 0;
  }
  pendingRoots.clear();
  pendingTexts.clear();
  if (locale === "zh-CN") {
    walk(document.body, "zh-CN");
    return;
  }
  void ensureConverter().then(() => {
    walk(document.body, "zh-TW");
    observeTraditional();
  });
}
