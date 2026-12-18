import { describe, expect, it } from "vitest";
import { ApiError, type JobItem } from "./api";
import {
  SOURCES,
  advancedSummary,
  buildInput,
  connReady,
  emptyJobForm,
  errorKeysOf,
  fieldErrorsOf,
  formFromItem,
  jobTarget,
  parseFieldErrors,
  sourceSummary,
  type JobForm,
} from "./jobs";

describe("数据源", () => {
  it("每种数据源用自己的官方 logo", () => {
    const tiles = SOURCES.filter((s) => s.value !== "files").map((s) => s.tile);
    expect(new Set(tiles).size).toBe(tiles.length);
  });

  it("数据源只有 mysql、postgres、redis、mongodb、files", () => {
    expect(SOURCES.map((s) => s.value)).toEqual(["mysql", "postgres", "redis", "mongodb", "files"]);
  });
});

describe("parseFieldErrors", () => {
  it("每行 [json.path] 原因 拆成字段 → 原因", () => {
    const msg =
      "[name] 名称不能为空，且不超过 64 个字\n[schedule.time] 时刻须写成 HH:MM\n[advanced.timeout_sec] 超时须在 1 分钟到 7 天之间";
    expect(parseFieldErrors(msg)).toEqual({
      name: ["名称不能为空，且不超过 64 个字"],
      "schedule.time": ["时刻须写成 HH:MM"],
      "advanced.timeout_sec": ["超时须在 1 分钟到 7 天之间"],
    });
  });
  it("同一字段多条原因都保留，不合格式的行忽略", () => {
    expect(parseFieldErrors("[paths] 须是绝对路径\n随便一句\n[paths] 不能含 ..")).toEqual({
      paths: ["须是绝对路径", "不能含 .."],
    });
  });
});

describe("fieldErrorsOf", () => {
  it("只把 400 + 11401 当作字段错误", () => {
    expect(fieldErrorsOf(new ApiError(400, 11401, "[name] 不能为空"))).toEqual({ name: ["不能为空"] });
    expect(fieldErrorsOf(new ApiError(400, 11000, "[name] 不能为空"))).toBeNull();
    expect(fieldErrorsOf(new Error("x"))).toBeNull();
  });
});

const ITEM = {
  id: 5,
  name: "superdog",
  source_type: "postgres",
  backup_mode: "incremental",
  server_id: 1,
  server_name: "web-01",
  conn_mode: "ssh",
  db_host: "172.17.0.2",
  db_port: 5432,
  db_user: "backup",
  db_password: "已设置",
  databases: ["superdog"],
  all_databases: false,
  auth_db: "",
  paths: null,
  excludes: null,
  repo_id: 1,
  repo_name: "群晖 DS920+",
  schedule: { kind: "daily", time: "03:00", weekday: 0, cron: "" },
  retention: { preset: "long", days: 7, weeks: 4, months: 6 },
  advanced: { timeout_sec: 7200, bandwidth_kbps: 0, compression: "auto", extra_args: null, full_interval_days: 0 },
  paused: false,
  next_run_at: 0,
  attention: false,
  forget_pending_at: 0,
  forget_pending_error: "",
  created_at: 0,
  updated_at: 0,
} satisfies JobItem;

/** 一份 PostgreSQL 物理增量表单；默认走直连，地址已填好 */
function pgPhysical(over: Partial<JobForm> = {}): JobForm {
  return {
    ...emptyJobForm(1),
    name: "superdog",
    source_type: "postgres",
    conn_mode: "direct",
    db_addr: "10.0.0.5:5432",
    db_user: "backup",
    backup_mode: "incremental",
    databases: ["superdog"],
    all_databases: false,
    extra_args: "--verbose",
    ...over,
  };
}

describe("备份方式与全量间隔", () => {
  it("默认逻辑导出，全量间隔写 7", () => {
    const f = emptyJobForm();
    expect(f.backup_mode).toBe("logical");
    expect(f.full_interval_days).toBe("7");
  });

  it("物理模式提交 backup_mode，库列表与附加参数置空，全量间隔是整数", () => {
    const { input, errors } = buildInput(pgPhysical());
    expect(errors).toEqual({});
    expect(input.backup_mode).toBe("incremental");
    expect(input.databases).toEqual([]);
    expect(input.all_databases).toBe(false);
    expect(input.advanced.extra_args).toEqual([]);
    expect(input.advanced.full_interval_days).toBe(7);
  });

  it("显式 0 原样提交，不静默变成默认 7", () => {
    const { input, errors } = buildInput(pgPhysical({ full_interval_days: "0" }));
    expect(errors).toEqual({});
    expect(input.advanced.full_interval_days).toBe(0);
  });

  it("逻辑导出省略 full_interval_days，由后端保留原值或按默认 7", () => {
    const { input, errors } = buildInput(pgPhysical({ backup_mode: "logical", full_interval_days: "0" }));
    expect(errors).toEqual({});
    expect(input.backup_mode).toBe("logical");
    expect(input.advanced).not.toHaveProperty("full_interval_days");
    expect(input.advanced.extra_args).toEqual(["--verbose"]);
  });

  it("非 PostgreSQL 即使表单里残留物理方式，也按逻辑导出提交", () => {
    const { input } = buildInput(pgPhysical({ source_type: "mysql" }));
    expect(input.backup_mode).toBe("logical");
    expect(input.advanced).not.toHaveProperty("full_interval_days");
  });

  it.each(["", "abc", "-1", "1.5", "366"])("全量间隔写成 %s 时给字段错误", (raw) => {
    const { errors } = buildInput(pgPhysical({ full_interval_days: raw }));
    expect(errors["advanced.full_interval_days"]).toHaveLength(1);
    expect(errors["advanced.full_interval_days"][0]).toMatch(/0 到 365/);
  });

  it("逻辑导出不校验全量间隔", () => {
    const { errors } = buildInput(pgPhysical({ backup_mode: "logical", full_interval_days: "abc" }));
    expect(errors["advanced.full_interval_days"]).toBeUndefined();
  });

  it("物理模式的来源摘要写整个集群，列表副标题也是", () => {
    expect(sourceSummary(pgPhysical(), "web-01").detail).toBe("整个集群");
    expect(jobTarget(ITEM)).toBe("整个集群");
    expect(jobTarget({ ...ITEM, backup_mode: "logical" })).toBe("superdog");
  });

  it("物理模式下不读库列表", () => {
    expect(connReady(pgPhysical())).toBe(false);
    expect(connReady(pgPhysical({ backup_mode: "logical" }))).toBe(true);
  });

  it("高级标题行显示全量间隔；0 写成不自动全量", () => {
    expect(advancedSummary(pgPhysical())).toMatch(/每 7 天全量$/);
    expect(advancedSummary(pgPhysical({ full_interval_days: "0" }))).toMatch(/不自动全量$/);
  });

  it("切换备份方式或数据源时清理不再生效字段的校验错误", () => {
    expect(errorKeysOf("backup_mode")).toEqual(
      expect.arrayContaining(["backup_mode", "databases", "advanced.extra_args", "advanced.full_interval_days"])
    );
    expect(errorKeysOf("source_type")).toEqual(
      expect.arrayContaining([
        "source_type",
        "backup_mode",
        "databases",
        "advanced.extra_args",
        "advanced.full_interval_days",
      ])
    );
  });
});

describe("formFromItem 读取备份方式", () => {
  it("已保存的物理任务带回物理方式与全量间隔（含 0）", () => {
    const f = formFromItem(ITEM);
    expect(f.backup_mode).toBe("incremental");
    expect(f.full_interval_days).toBe("0");
  });

  it("旧接口数据没有 backup_mode 与 full_interval_days 时按逻辑导出、默认 7 天", () => {
    const f = formFromItem({
      ...ITEM,
      backup_mode: undefined,
      advanced: { ...ITEM.advanced, full_interval_days: undefined },
    });
    expect(f.backup_mode).toBe("logical");
    expect(f.full_interval_days).toBe("7");
  });
});
