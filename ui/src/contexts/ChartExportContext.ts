// SPDX-License-Identifier: MPL-2.0

import React from "react";
import type { ChartExportConfig } from "../lib/chartUtils";

type ChartExportGetter = () => ChartExportConfig;

export interface ChartExportContextValue {
  registerChartExport: (chartId: string, getConfig: ChartExportGetter) => void;
  unregisterChartExport: (
    chartId: string,
    getConfig: ChartExportGetter,
  ) => void;
  getChartExport: (chartId: string) => ChartExportConfig | undefined;
}

export const ChartExportContext = React.createContext<ChartExportContextValue>({
  registerChartExport: () => {},
  unregisterChartExport: () => {},
  getChartExport: () => undefined,
});

export const useChartExport = (
  chartId: string,
  config: ChartExportConfig,
): void => {
  const { registerChartExport, unregisterChartExport } =
    React.useContext(ChartExportContext);
  const configRef = React.useRef(config);

  React.useEffect(() => {
    configRef.current = config;
  }, [config]);

  React.useEffect(() => {
    const getConfig = () => configRef.current;
    registerChartExport(chartId, getConfig);
    return () => {
      unregisterChartExport(chartId, getConfig);
    };
  }, [chartId, registerChartExport, unregisterChartExport]);
};
