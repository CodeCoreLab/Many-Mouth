const FADE_CLASS = "color-fade";
const PROVIDER_FADE_CLASS = "provider-fade";
const MONO_CLASS = "login-mono";
const FADE_DURATION_MS = 480;

let fadeTimer = 0;

function runFade(className: string, duration: number): void {
  const root = document.documentElement;
  if (fadeTimer) window.clearTimeout(fadeTimer);
  root.classList.remove(FADE_CLASS, PROVIDER_FADE_CLASS);
  root.classList.add(className);
  fadeTimer = window.setTimeout(() => {
    fadeTimer = 0;
    root.classList.remove(FADE_CLASS, PROVIDER_FADE_CLASS);
  }, duration + 80);
}

/** 临时开启全量颜色变量过渡（主题明暗切换）。 */
export function startColorTransition(duration = FADE_DURATION_MS): void {
  runFade(FADE_CLASS, duration);
}

/** 切换后端：只渐变主题色与页面底色，其余固定色直接切换，避免整页每帧重算重绘。 */
export function startProviderTransition(duration = FADE_DURATION_MS): void {
  runFade(PROVIDER_FADE_CLASS, duration);
}

/** 登录页进入主页面后，把黑白配色渐进过渡到当前后端主题色。 */
export function releaseLoginMono(): void {
  const root = document.documentElement;
  if (!root.classList.contains(MONO_CLASS)) return;
  startColorTransition();
  // 主页面先以黑白挂载两帧，再移除 login-mono，触发整页颜色渐变
  window.requestAnimationFrame(() => {
    window.requestAnimationFrame(() => {
      root.classList.remove(MONO_CLASS);
    });
  });
}
