import { useEffect, useRef, useState } from "react";
import type React from "react";

const STEPS = [0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1, 1.1, 1.25, 1.5, 1.75, 2];
const MIN = STEPS[0];
const MAX = STEPS[STEPS.length - 1];
const clamp = (z: number) => Math.min(MAX, Math.max(MIN, Math.round(z * 100) / 100));

/**
 * A diagram's zoom (the workflow editor's process, 2026-11-29: "zoom in zoom
 * out"), remembered in this browser: in and out by steps, back to 100%, fit to
 * the width of `scroller`, and ⌘/Ctrl + the scroll wheel (a trackpad pinch) on
 * it. `content` is what is zoomed: its width at 100% is what fits.
 */
export function useCanvasZoom(storageKey: string, scroller: React.RefObject<HTMLElement | null>, content: React.RefObject<HTMLElement | null>) {
  const [zoom, setZoomState] = useState<number>(() => {
    try {
      const v = Number(localStorage.getItem(storageKey));
      return v > 0 ? clamp(v) : 1;
    } catch {
      return 1;
    }
  });
  const setZoom = (z: number) => {
    const next = clamp(z);
    setZoomState(next);
    try {
      localStorage.setItem(storageKey, String(next));
    } catch {
      // The zoom still applies; it just isn't remembered.
    }
  };
  const zoomIn = () => setZoom(STEPS.find(s => s > zoom + 0.001) ?? MAX);
  const zoomOut = () => setZoom([...STEPS].reverse().find(s => s < zoom - 0.001) ?? MIN);
  const fit = () => {
    const box = scroller.current, el = content.current;
    if (!box || !el) return;
    const natural = el.getBoundingClientRect().width / zoom;
    if (natural > 0) setZoom(Math.min(1, (box.clientWidth - 24) / natural));
  };
  // ⌘/Ctrl + wheel zooms instead of scrolling (a listener that may cancel the
  // scroll), on the scroller whenever it is there: a page that shows a loading
  // state first has none on its first render.
  const attached = useRef<{ box: HTMLElement; onWheel: (e: WheelEvent) => void } | null>(null);
  useEffect(() => {
    const box = scroller.current;
    if (box === (attached.current?.box ?? null)) return;
    if (attached.current) attached.current.box.removeEventListener("wheel", attached.current.onWheel);
    attached.current = null;
    if (!box) return;
    const onWheel = (e: WheelEvent) => {
      if (!(e.ctrlKey || e.metaKey)) return;
      e.preventDefault();
      setZoomState(z => {
        const next = clamp(z * (e.deltaY < 0 ? 1.1 : 1 / 1.1));
        try { localStorage.setItem(storageKey, String(next)); } catch { /* not remembered */ }
        return next;
      });
    };
    box.addEventListener("wheel", onWheel, { passive: false });
    attached.current = { box, onWheel };
  });
  useEffect(() => () => {
    if (attached.current) attached.current.box.removeEventListener("wheel", attached.current.onWheel);
  }, []);
  return { zoom, setZoom, zoomIn, zoomOut, fit, min: MIN, max: MAX };
}
