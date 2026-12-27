// 多后端维度：统一维护 Provider 的展示信息与默认值，后续接入后端时只需扩展这里。
export type ProviderId = "trae" | "xhx" | "buddy";

export type ProviderInfo = {
  id: ProviderId;
  label: string;
  description: string;
  /** 顶栏 / 标签页 / 仪表盘使用的图标文件（带版本参数避免缓存旧图标） */
  logo: string;
  /** 徽标配色，保持与全站浅色底 + 深色文字的风格一致 */
  badgeClassName: string;
  /** 用量图表等场景使用的该后端主题色 */
  themeColor: string;
  /** 模型目录内置在程序里；设置页手填的模型会追加在内置目录之后 */
  builtinCatalog?: boolean;
};

export const PROVIDERS: readonly ProviderInfo[] = [
  {
    id: "trae",
    label: "Trae",
    description: "Trae 上游后端",
    logo: "logo.svg?v=2",
    badgeClassName: "bg-green-50 text-green-700",
    themeColor: "#15803d",
  },
  {
    id: "xhx",
    label: "Xhx",
    description: "Xhx 上游后端",
    logo: "logo-xhx.svg?v=2",
    badgeClassName: "bg-[#F0EDF5] text-[#6B5A8C]",
    themeColor: "#6b5a8c",
  },
  {
    id: "buddy",
    label: "Buddy",
    description: "Buddy 上游后端",
    logo: "logo-buddy.svg?v=2",
    badgeClassName: "bg-cyan-50 text-cyan-700",
    themeColor: "#0e7490",
    builtinCatalog: true,
  },
];

export const DEFAULT_PROVIDER: ProviderId = "trae";

export function isProviderId(value: unknown): value is ProviderId {
  return PROVIDERS.some((provider) => provider.id === value);
}

/** 把后端返回的 provider 字段归一化为已知枚举，未知值回退到默认后端。 */
export function resolveProvider(value: unknown): ProviderId {
  return isProviderId(value) ? value : DEFAULT_PROVIDER;
}

export function providerInfo(value: unknown): ProviderInfo {
  const id = resolveProvider(value);
  return PROVIDERS.find((provider) => provider.id === id) ?? PROVIDERS[0];
}

/** 统一筛选匹配：all 表示不限；数据未带 provider 时按默认后端处理。 */
export function matchesProvider(value: unknown, selected: string): boolean {
  if (!selected || selected === "all") return true;
  return resolveProvider(value) === selected;
}
