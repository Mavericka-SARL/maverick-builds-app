import { lazy } from "react";

// The Forecast widget, loaded when a dashboard first shows one: it draws with
// the chart library, as the chart widget does (lazyChart.ts).
export const ForecastWidget = lazy(() => import("./ForecastWidget").then(m => ({ default: m.ForecastWidget })));

// The Optimisation widget (D23), loaded the same way: it draws a chart too.
export const OptimisationWidget = lazy(() => import("./OptimisationWidget").then(m => ({ default: m.OptimisationWidget })));
