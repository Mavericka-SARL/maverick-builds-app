// Only the fields asserted by UAT. These contracts are independent of the
// product source because it currently lives in a separate feature worktree.
export interface Method {
  id: string;
  name: string;
  version: string;
  usable: boolean;
  failed?: string;
  setting: { enabled: boolean; pinned_version?: string };
}
export interface Registration {
  runs_in?: "sandbox" | "provider";
  id: string;
  name: string;
  version: number;
  tested_version?: number;
  tested_at?: string;
  test_job_id?: string;
  test_result?: { passed?: boolean; error?: string };
  test_error?: string;
}
export interface ForecastSeries {
  key: Record<string, string>;
  selected: string;
  history: number[];
  forecasts: Record<string, { mean: number[]; lo: Record<string, number[]>; hi: Record<string, number[]> }>;
  scores: Record<string, Record<string, number | null>>;
}
export interface PlanCell {
  key: Record<string, string>;
  period: string;
  after: number;
}
export interface GridCells { cells?: Record<string, number | null> }
