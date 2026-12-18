// 快照页的辅助函数。纯函数，不依赖界面。
import type { SnapshotEntry, SnapshotItem, SnapshotList, SnapshotChain, SnapshotReason } from "./api";

export const REASON_LABEL: Record<SnapshotReason, string> = {
  last: "最近",
  daily: "每天",
  weekly: "每周",
  monthly: "每月",
  dependency: "被后续增量依赖",
};

const CHAIN_KIND_LABEL: Record<string, string> = { full: "全量", inc: "增量" };

/** 各增量引擎按链的集群身份生成展示名；PostgreSQL 的身份是「system_identifier/主版本」 */
const CHAIN_ENGINE_LABEL: Record<string, (identity: string) => string> = {
  "pg-physical": (identity) => {
    const major = identity.split("/")[1] ?? "";
    return /^\d+$/.test(major) ? `PostgreSQL ${major}` : "PostgreSQL";
  },
};

/** 增量引擎的展示名；未登记的引擎（例如升级后端后新接入的引擎）直接显示引擎名 */
export function engineLabel(engine: string, identity = ""): string {
  return CHAIN_ENGINE_LABEL[engine]?.(identity) ?? engine;
}

/** 增量快照按单个快照自身的标签判定，不能按任务当前的备份方式一刀切 */
export function isChainSnapshot(snap: Pick<SnapshotItem, "chain">): snap is { chain: SnapshotChain } {
  return !!snap.chain;
}

/** 增量快照的备份类型文字；元数据损坏无法判定时为「类型未知」 */
export function chainKindLabel(p: Pick<SnapshotChain, "kind">): string {
  return CHAIN_KIND_LABEL[p.kind] ?? "类型未知";
}

/** 增量快照的所属链与链内位置，例如「链 ch-… · 第 2 个」 */
export function chainLabel(p: Pick<SnapshotChain, "chain_id" | "seq">): string {
  const chain = p.chain_id ? `链 ${p.chain_id}` : "链未知";
  return p.seq > 0 ? `${chain} · 第 ${p.seq} 个` : chain;
}

/** 增量模式且全量间隔为 0 的任务要持续提醒不会自动做全量 */
export function noFullIntervalWarning(list: Pick<SnapshotList, "backup_mode" | "full_interval_days">): boolean {
  return list.backup_mode === "incremental" && list.full_interval_days === 0;
}

/** 新增量相对最大值的百分比（0-100）。未知（负数）和 0 不画条；有数据时至少露出 2% */
export function addedPercent(added: number, max: number): number {
  if (added <= 0 || max <= 0) return 0;
  return Math.min(100, Math.max(2, Math.round((added / max) * 100)));
}

function pad(n: number) {
  return String(n).padStart(2, "0");
}

/** 快照时间：「今天 03:05」「昨天 23:00」，更早写「10月2日 03:00」 */
export function fmtSnapshotTime(unix: number, now: Date = new Date()): string {
  const d = new Date(unix * 1000);
  const day0 = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const diff = Math.round((day0(now) - day0(d)) / 86400_000);
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  if (diff === 0) return `今天 ${hm}`;
  if (diff === 1) return `昨天 ${hm}`;
  const md = `${d.getMonth() + 1}月${d.getDate()}日`;
  return `${d.getFullYear() === now.getFullYear() ? md : `${d.getFullYear()}年${md}`} ${hm}`;
}

/** 文件树的起点：快照只记录了一个目录时从它开始，否则从根开始 */
export function rootPath(snap: Pick<SnapshotItem, "paths">): string {
  return snap.paths.length === 1 ? snap.paths[0] : "/";
}

/** 去掉被其他所选目录包含的项：打包时目录已经带上了它们 */
export function withoutDescendants(picked: SnapshotEntry[]): SnapshotEntry[] {
  return picked.filter((e) => !picked.some((o) => o !== e && o.type === "dir" && e.path.startsWith(`${o.path}/`)));
}

/** 所选项汇总：全是文件时给出总大小，含目录时大小未知 */
export function pickedSummary(picked: SnapshotEntry[]): { count: number; bytes: number | null } {
  const top = withoutDescendants(picked);
  const bytes = top.every((e) => e.type === "file") ? top.reduce((n, e) => n + e.size, 0) : null;
  return { count: top.length, bytes };
}

/** 文件名里第一个点开始的后缀，例如 shop.sql.gz 的「.sql.gz」 */
export function fileSuffix(filename: string): string {
  const i = filename.indexOf(".");
  return i < 0 ? "" : filename.slice(i);
}
