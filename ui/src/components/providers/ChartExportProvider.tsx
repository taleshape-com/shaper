// SPDX-License-Identifier: MPL-2.0

import React from "react";
import {
  ChartExportContext,
  type ChartExportContextValue,
} from "../../contexts/ChartExportContext";
import type { ChartExportConfig } from "../../lib/chartUtils";

export const ChartExportProvider = ({
  children,
}: {
  children: React.ReactNode;
}) => {
  const registryRef = React.useRef(new Map<string, () => ChartExportConfig>());

  const value = React.useMemo<ChartExportContextValue>(
    () => ({
      registerChartExport: (chartId, getConfig) => {
        registryRef.current.set(chartId, getConfig);
      },
      unregisterChartExport: (chartId, getConfig) => {
        if (registryRef.current.get(chartId) === getConfig) {
          registryRef.current.delete(chartId);
        }
      },
      getChartExport: (chartId) => {
        return registryRef.current.get(chartId)?.();
      },
    }),
    [],
  );

  return (
    <ChartExportContext.Provider value={value}>
      {children}
    </ChartExportContext.Provider>
  );
};
