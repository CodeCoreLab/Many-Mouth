import { clsx, type ClassValue } from "clsx";
import { extendTailwindMerge } from "tailwind-merge";

// 自定义字号 text-13 / text-28 不在 tailwind-merge 默认表里，会被当成文字颜色类，
// 和 text-success 等颜色类同组互斥时被丢掉，这里显式登记为字号类。
const twMerge = extendTailwindMerge({
  extend: {
    classGroups: {
      "font-size": [{ text: ["13", "28"] }],
    },
  },
});

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}
