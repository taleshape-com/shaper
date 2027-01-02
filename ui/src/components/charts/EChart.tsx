// SPDX-License-Identifier: MPL-2.0

import {
  BarChart,
  BoxplotChart,
  GaugeChart,
  LineChart,
  PieChart,
  ScatterChart,
} from "echarts/charts";
import {
  AxisPointerComponent,
  DatasetComponent,
  GraphicComponent,
  GridComponent,
  GridSimpleComponent,
  LegendComponent,
  LegendPlainComponent,
  LegendScrollComponent,
  MarkLineComponent,
  TitleComponent,
  TooltipComponent,
  TransformComponent,
} from "echarts/components";

import * as echarts from "echarts/core";
import { LabelLayout, UniversalTransition } from "echarts/features";
import { CanvasRenderer, SVGRenderer } from "echarts/renderers";
import { debounce } from "lodash";
import { useEffect, useRef, useState } from "react";
import { areChartFontsReady, waitForChartFonts } from "../../lib/chartUtils";
import { getRenderMode } from "../../lib/utils";

interface EChartProps {
  option: echarts.EChartsCoreOption;
  events?: Record<string, (param: any) => void>;
  onChartReady?: (chart: echarts.ECharts) => void;
  onResize?: (chart: echarts.ECharts) => void;
  onFontsReady?: () => void;
  [key: string]: any;
}

echarts.use([
  BarChart,
  LineChart,
  GaugeChart,
  BoxplotChart,
  ScatterChart,
  PieChart,
  TitleComponent,
  TooltipComponent,
  GridComponent,
  DatasetComponent,
  TransformComponent,
  AxisPointerComponent,
  GraphicComponent,
  GridComponent,
  GridSimpleComponent,
  LegendComponent,
  LegendPlainComponent,
  LegendScrollComponent,
  MarkLineComponent,
  LabelLayout,
  UniversalTransition,
  // SVG renderer as default because it looks sharper
  // and allows zooming in browser and PDFs
  SVGRenderer,
  // Using canvas renderer to support downloading as PNG
  CanvasRenderer,
]);

const optionSettings = {
  replaceMerge: "series",
  lazyUpdate: true,
};

// Detect Safari browser
const isSafari = (): boolean => {
  if (typeof window === "undefined") return false;
  const userAgent = window.navigator.userAgent;
  return /^((?!chrome|android).)*safari/i.test(userAgent);
};

export const EChart = ({
  option,
  events = {},
  onChartReady,
  onResize,
  onFontsReady,
  ...props
}: EChartProps) => {
  const chartRef = useRef<HTMLDivElement>(null);
  const prevEventKeysRef = useRef<string[]>([]);
  const onFontsReadyRef = useRef(onFontsReady);
  const [fontsVersion, setFontsVersion] = useState(0);

  useEffect(() => {
    onFontsReadyRef.current = onFontsReady;
  }, [onFontsReady]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: fontsVersion intentionally re-initializes ECharts once custom fonts finish loading
  useEffect(() => {
    const el = chartRef.current;
    if (!el) return;

    // Wait for configured chart fonts (including custom --shaper-font / --shaper-display-font
    // overrides) before initializing ECharts so ZRender's text-width cache is populated with
    // real font metrics instead of fallback-font widths.
    if (!areChartFontsReady(el)) {
      let cancelled = false;
      void waitForChartFonts(el).then(() => {
        if (!cancelled) {
          onFontsReadyRef.current?.();
          setFontsVersion((v) => v + 1);
        }
      });
      return () => {
        cancelled = true;
      };
    }

    // Use canvas renderer for Safari, SVG for other browsers
    const renderer = isSafari() ? "canvas" : "svg";
    const chart = echarts.init(el, null, { renderer });
    if (onChartReady) {
      onChartReady(chart);
    }

    const resizeChart = debounce(() => {
      if (chartRef.current) {
        const chart = echarts.getInstanceByDom(chartRef.current);
        if (chart) {
          chart.resize();
          if (onResize) {
            onResize(chart);
          }
        }
      }
    }, 50);

    const resizeObserver = new ResizeObserver(() => {
      resizeChart();
    });
    resizeObserver.observe(el);

    // TODO: I am not sure if this is needed and if it even does anything
    const handlePrint = () => {
      if (chartRef.current) {
        const chart = echarts.getInstanceByDom(chartRef.current);
        if (chart) {
          chart.resize();
          if (onResize) {
            onResize(chart);
          }
        }
      }
    };
    window.addEventListener("beforeprint", handlePrint);
    window.addEventListener("afterprint", handlePrint);

    return () => {
      chart?.dispose();
      prevEventKeysRef.current = [];
      resizeChart.cancel();
      resizeObserver.unobserve(el);
      resizeObserver.disconnect();
      window.removeEventListener("beforeprint", handlePrint);
      window.removeEventListener("afterprint", handlePrint);
    };
  }, [onChartReady, onResize, fontsVersion]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: fontsVersion re-attaches event listeners after ECharts re-initializes
  useEffect(() => {
    if (!chartRef.current) return;
    const chart = echarts.getInstanceByDom(chartRef.current);
    if (!chart) return;

    // Remove previous event listeners
    prevEventKeysRef.current.forEach((key) => {
      chart.off(key);
    });

    // Attach new event listeners
    const currentEventKeys = Object.keys(events);
    currentEventKeys.forEach((key) => {
      const handler = events[key];
      if (typeof handler === "function") {
        chart.on(key, handler);
      }
    });

    // Update previous event keys
    prevEventKeysRef.current = currentEventKeys;
  }, [events, fontsVersion]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: fontsVersion re-applies chart options after ECharts re-initializes
  useEffect(() => {
    const el = chartRef.current;
    if (!el) return;
    const chart = echarts.getInstanceByDom(el);
    if (!chart) return;

    // If --shaper-font / --shaper-display-font changed dynamically to an unloaded custom font,
    // wait for it to load before measuring and rendering new options.
    if (!areChartFontsReady(el)) {
      let cancelled = false;
      void waitForChartFonts(el).then(() => {
        if (!cancelled) {
          onFontsReadyRef.current?.();
          setFontsVersion((v) => v + 1);
        }
      });
      return () => {
        cancelled = true;
      };
    }

    const isPdfMode = getRenderMode() === "pdf";
    const prefersReducedMotion =
      typeof window !== "undefined" &&
      typeof window.matchMedia === "function" &&
      window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    const effectiveOption: echarts.EChartsCoreOption =
      isPdfMode || prefersReducedMotion
        ? { ...option, animation: false }
        : option;
    chart.setOption(effectiveOption, optionSettings);
  }, [option, fontsVersion]);

  return (
    <div ref={chartRef} style={{ imageRendering: "crisp-edges" }} {...props} />
  );
};
