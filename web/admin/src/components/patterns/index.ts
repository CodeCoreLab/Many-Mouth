// 业务模式组件统一出口：页面只从 patterns 导入，保证视觉与交互一致。
export { PageHeader } from "./page-header";
export { SectionCard } from "./section-card";
export { StatCard } from "./stat-card";
export { EmptyState } from "./empty-state";
export { DataTable, type DataTableColumn, type DataTableProps } from "./data-table";
export { FilterBar } from "./filter-bar";
export { FormDialog } from "./form-dialog";
export { ConfirmDialog } from "./confirm-dialog";
export {
  StatusBadge,
  resolveStatus,
  type StatusTone,
  type StatusDomain,
  type StatusPresentation,
} from "./status-badge";
export { ProviderBadge } from "./provider-badge";
export {
  ProviderFilter,
  type ProviderFilterValue,
} from "./provider-filter";
