import { useEffect, useRef, type RefObject } from "react";

export const ZOOM_MIN = 0.25;
export const ZOOM_MAX = 2.5;
export const ZOOM_STEP = 1.2;
export const clampZoom = (z: number) => Math.min(ZOOM_MAX, Math.max(ZOOM_MIN, z));

/** Ctrl+wheel (and trackpad pinch, which browsers report the same way) zooms;
 *  a plain wheel keeps scrolling. Attached natively because React registers
 *  onWheel as passive, so preventDefault there cannot stop the browser's own
 *  page zoom. */
export function useWheelZoom(ref: RefObject<HTMLElement | null>, zoomBy: (factor: number) => void) {
  const latest = useRef(zoomBy);
  useEffect(() => { latest.current = zoomBy; });
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      if (!e.ctrlKey && !e.metaKey) return;
      e.preventDefault();
      latest.current(e.deltaY < 0 ? ZOOM_STEP : 1 / ZOOM_STEP);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [ref]);
}
