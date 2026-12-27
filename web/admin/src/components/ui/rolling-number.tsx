import { useEffect, useLayoutEffect, useMemo, useRef } from "react";
import { cn } from "../../lib/cn";

// 逐位上滑跳位：旧数字向上淡出，新数字从下方滑入，只动变化的数位。
const SLIDE_DURATION_MS = 420;
const SLIDE_EASING = "cubic-bezier(0.22, 1, 0.36, 1)";

type Token =
  | { type: "digit"; key: string; digit: number }
  | { type: "char"; key: string; char: string };

/** 按数位拆分：数字与字符都从右往左编号，位数变化时已存在的位保持同一身份，不会整串重挂载。 */
function tokenize(text: string): Token[] {
  const chars = Array.from(text);
  const tokens: Token[] = [];
  let digitSlot = 0;
  let charSlot = 0;
  for (let index = chars.length - 1; index >= 0; index -= 1) {
    const char = chars[index];
    if (char >= "0" && char <= "9") {
      tokens.unshift({ type: "digit", key: `d${digitSlot}`, digit: Number(char) });
      digitSlot += 1;
    } else {
      tokens.unshift({ type: "char", key: `c${charSlot}`, char });
      charSlot += 1;
    }
  }
  return tokens;
}

function prefersReducedMotion(): boolean {
  try {
    return window.matchMedia?.("(prefers-reduced-motion: reduce)").matches ?? false;
  } catch {
    return false;
  }
}

const SHARP_GLYPH = ".rolling-number__glyph:not(.rolling-number__glyph--blur)";
const BLUR_GLYPH = ".rolling-number__glyph--blur";

/** 静止层只放清晰字形，避免滤镜和多余节点影响清晰度。 */
function createLayer(digit: number): HTMLSpanElement {
  const layer = document.createElement("span");
  layer.className = "rolling-number__layer";
  const sharp = document.createElement("span");
  sharp.className = "rolling-number__glyph";
  sharp.textContent = String(digit);
  layer.appendChild(sharp);
  return layer;
}

/** 滚动动画期间临时补一个预模糊字形，动画结束移除。 */
function addBlurGlyph(layer: HTMLSpanElement, digit: number): HTMLSpanElement {
  const blurred = document.createElement("span");
  blurred.className = "rolling-number__glyph rolling-number__glyph--blur";
  blurred.textContent = String(digit);
  layer.appendChild(blurred);
  return blurred;
}

function removeBlurGlyph(layer: HTMLSpanElement): void {
  layer.querySelector(BLUR_GLYPH)?.remove();
}

function setLayerDigit(layer: HTMLSpanElement, digit: number): void {
  const text = String(digit);
  layer.querySelectorAll<HTMLSpanElement>(".rolling-number__glyph").forEach((glyph) => {
    glyph.textContent = text;
  });
}

function SlideDigit({ digit }: { digit: number }) {
  const windowRef = useRef<HTMLSpanElement | null>(null);
  const layerRef = useRef<HTMLSpanElement | null>(null);
  const digitRef = useRef(digit);
  const cleanupRef = useRef<(() => void) | null>(null);

  useLayoutEffect(() => {
    const frame = windowRef.current;
    if (!frame) return;
    if (!layerRef.current) {
      const layer = createLayer(digit);
      frame.appendChild(layer);
      layerRef.current = layer;
      digitRef.current = digit;
      return;
    }
    const prev = digitRef.current;
    if (prev === digit) return;
    cleanupRef.current?.();
    cleanupRef.current = null;
    const oldLayer = layerRef.current;
    if (!oldLayer || prefersReducedMotion()) {
      if (oldLayer) {
        setLayerDigit(oldLayer, digit);
        oldLayer.style.transform = "";
      }
      digitRef.current = digit;
      return;
    }
    const newLayer = createLayer(digit);
    frame.appendChild(newLayer);
    layerRef.current = newLayer;
    digitRef.current = digit;
    // 滚动期间给窗口上下沿加渐隐遮罩，避免数字进出时露出硬裁切边
    frame.classList.add("rolling-number__window--rolling");
    const oldSharp = oldLayer.querySelector<HTMLElement>(SHARP_GLYPH);
    const newSharp = newLayer.querySelector<HTMLElement>(SHARP_GLYPH);
    const oldBlur = addBlurGlyph(oldLayer, prev);
    const newBlur = addBlurGlyph(newLayer, digit);

    // 只动画位移与透明度；窗口高度等于行高，整格滑出/滑入，避免残留重影
    const animations: Animation[] = [
      oldLayer.animate(
        [{ transform: "translateY(0)" }, { transform: "translateY(-100%)" }],
        { duration: SLIDE_DURATION_MS, easing: SLIDE_EASING, fill: "both" },
      ),
      newLayer.animate(
        [{ transform: "translateY(100%)" }, { transform: "translateY(0)" }],
        { duration: SLIDE_DURATION_MS, easing: SLIDE_EASING },
      ),
    ];
    if (oldSharp) {
      animations.push(
        oldSharp.animate([{ opacity: 1 }, { opacity: 0 }], {
          duration: SLIDE_DURATION_MS,
          easing: SLIDE_EASING,
          fill: "both",
        }),
      );
    }
    animations.push(
      oldBlur.animate(
        [{ opacity: 0 }, { opacity: 0.55, offset: 0.35 }, { opacity: 0 }],
        { duration: SLIDE_DURATION_MS, easing: SLIDE_EASING, fill: "both" },
      ),
    );
    if (newSharp) {
      animations.push(
        newSharp.animate([{ opacity: 0 }, { opacity: 1 }], {
          duration: SLIDE_DURATION_MS,
          easing: SLIDE_EASING,
        }),
      );
    }
    animations.push(
      newBlur.animate(
        [{ opacity: 0 }, { opacity: 0.45, offset: 0.35 }, { opacity: 0 }],
        { duration: SLIDE_DURATION_MS, easing: SLIDE_EASING },
      ),
    );
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      frame.classList.remove("rolling-number__window--rolling");
      removeBlurGlyph(newLayer);
      oldLayer.remove();
    };
    const cleanup = () => {
      animations.forEach((animation) => animation.cancel());
      removeBlurGlyph(oldLayer);
      removeBlurGlyph(newLayer);
      frame.classList.remove("rolling-number__window--rolling");
      oldLayer.remove();
    };
    animations[0].addEventListener("finish", finish);
    const timer = window.setTimeout(finish, SLIDE_DURATION_MS + 80);
    cleanupRef.current = () => {
      window.clearTimeout(timer);
      finish();
      cleanup();
    };
  }, [digit]);

  useEffect(
    () => () => {
      cleanupRef.current?.();
      cleanupRef.current = null;
    },
    [],
  );

  return (
    <span className="rolling-number__slot" aria-hidden="true">
      {/* 占位数字撑出与普通文字一致的宽度、行高和基线，不参与显示 */}
      <span className="rolling-number__sizer">{digit}</span>
      <span ref={windowRef} className="rolling-number__window" />
    </span>
  );
}

/** 逐位上滑跳位数字：首次挂载直接显示目标值，后续数值变化时只有变化的数位翻动。 */
export function RollingNumber({
  value,
  format,
  prefix = "",
  suffix = "",
  className,
}: {
  value: number;
  format?: (value: number) => string;
  prefix?: string;
  suffix?: string;
  className?: string;
}) {
  const text = `${prefix}${format ? format(value) : String(value)}${suffix}`;
  const tokens = useMemo(() => tokenize(text), [text]);

  return (
    <span className={cn("inline whitespace-pre tabular-nums", className)}>
      <span className="sr-only">{text}</span>
      <span aria-hidden="true">
        {tokens.map((token) =>
          token.type === "digit" ? (
            <SlideDigit key={token.key} digit={token.digit} />
          ) : (
            <span key={token.key}>{token.char}</span>
          ),
        )}
      </span>
    </span>
  );
}
