/**
 * Leaving a changed screen (target UI proposal, docs/ui-vision 11): a screen
 * with unsaved work registers here; the console asks before it changes page,
 * offering Keep editing, Discard and leave, or Save and leave — and leaves
 * only after a save that succeeded. The browser's own prompt (reload, close)
 * stays useUnsavedGuard's beforeunload.
 */
export interface LeaveGuard {
  /** Whether the screen holds unsaved work now. */
  dirty: () => boolean;
  /** Saves it; true when the save succeeded. Absent: only discard is offered. */
  save?: () => Promise<boolean>;
  /** What would be lost, for the question: "this dashboard", "the metric". */
  what: string;
}

type Asker = (dirty: LeaveGuard[], proceed: () => void) => void;

const guards = new Set<LeaveGuard>();
let asker: Asker | null = null;

/** Registers a guard; returns its removal. */
export function registerLeaveGuard(g: LeaveGuard): () => void {
  guards.add(g);
  return () => { guards.delete(g); };
}

/** The console's dialog answers the question; without one nothing is asked. */
export function setLeaveAsker(a: Asker | null) {
  asker = a;
}

/** Runs proceed now when nothing is unsaved, else after the person chose. */
export function requestLeave(proceed: () => void) {
  const dirty = [...guards].filter((g) => g.dirty());
  if (dirty.length === 0 || !asker) { proceed(); return; }
  asker(dirty, proceed);
}
