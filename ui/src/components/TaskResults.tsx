// SPDX-License-Identifier: MPL-2.0

import { RelativeDate } from "./RelativeDate";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "./tremor/Accordion";
import { Callout } from "./tremor/Callout";
import { Card } from "./tremor/Card";
import { Table } from "./tremor/Table";

export interface TaskQueryResult {
  sql: string;
  duration: number;
  error?: string;
  resultColumns: string[];
  resultRows: any[][];
  stopExecution?: boolean;
}

export interface TaskResult {
  startedAt: number;
  nextRunAt: number;
  success: boolean;
  totalQueries: number;
  queries: TaskQueryResult[];
}

interface TaskResultsProps {
  data?: TaskResult;
  loading?: boolean;
}

export function TaskResults({ data, loading }: TaskResultsProps) {
  if (loading) {
    return (
      <div className="p-8 flex items-center justify-center">
        <div className="text-center">
          <div className="animate-spin h-8 w-8 border-2 border-cb dark:border-db border-t-cprimary dark:border-t-dprimary rounded-full mx-auto mb-4"></div>
          <p className="text-ctext2 dark:text-dtext2">Running task...</p>
        </div>
      </div>
    );
  }

  if (!data) {
    return (
      <div className="p-8 flex items-center justify-center h-full">
        <div className="text-center">
          <p className="text-ctext2 dark:text-dtext2 text-lg">
            Click Run to execute the task now. Task is scheduled when you save
            it.
          </p>
        </div>
      </div>
    );
  }

  return (
    <div className="p-4 space-y-4 flex flex-col h-full">
      <div className="flex items-center justify-between">
        <div className="flex items-center gap-2 text-sm text-ctext2 dark:text-dtext2">
          <span
            className={`px-2 py-1 rounded-sm text-sm font-medium ${
              data.success
                ? "text-cprimary dark:text-dprimary"
                : "bg-cerr text-ctexti dark:bg-derra dark:text-dtexti"
            }`}
          >
            {data.success ? "Success" : "Failed"}
          </span>
          {data.nextRunAt && data.nextRunAt !== 0 && (
            <span className="bg-cprimary dark:bg-dprimary text-ctexti dark:text-dtexti px-2 py-1 rounded-sm">
              {data.nextRunAt === -1 ? (
                "If task is saved, it will run on system startup"
              ) : (
                <>
                  If task is saved, next run{" "}
                  <RelativeDate date={new Date(data.nextRunAt)} />
                </>
              )}
            </span>
          )}
        </div>
        <div className="text-xs text-ctext2 dark:text-dtext2 mr-4">
          Total Duration:
          <span className="ml-2">
            {data.queries.reduce((acc, q) => acc + q.duration, 0)}ms
          </span>
        </div>
      </div>

      {data.queries.length ? (
        data.queries.map((query, index) => (
          <Card key={index}>
            <div className="space-y-3 p-4">
              <div className="flex items-start justify-between">
                <h3 className="text-sm font-medium text-ctext dark:text-dtext">
                  Query {index + 1}/{data.totalQueries}
                </h3>
                <div className="flex items-center gap-2 text-xs text-ctext2 dark:text-dtext2">
                  <span>{query.duration}ms</span>
                  {query.error && (
                    <span className="px-2 py-1 bg-cerr text-ctexti dark:bg-derr dark:text-dtexti rounded-sm">
                      Error
                    </span>
                  )}
                </div>
              </div>

              {query.stopExecution && (
                <Callout
                  className="mb-4"
                  title="Query stopped script execution"
                  variant="neutral"
                >
                  The query returned the single boolean "false" which signals
                  that the script should stop executing further queries.
                </Callout>
              )}

              <Accordion type="single" collapsible>
                <AccordionItem value="sql" className="border-none">
                  <AccordionTrigger className="py-1 text-xs text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext">
                    <span>SQL</span>
                  </AccordionTrigger>
                  <AccordionContent className="pt-1">
                    <pre className="text-xs bg-cbgs dark:bg-dbgs p-2 rounded-sm border border-cb dark:border-db overflow-x-auto">
                      <code>{query.sql}</code>
                    </pre>
                  </AccordionContent>
                </AccordionItem>
              </Accordion>

              {query.error ? (
                <div className="p-2 bg-cerr dark:bg-derr rounded-sm">
                  <p className="text-sm text-ctexti dark:text-dtexti">
                    <strong>Error:</strong> {query.error}
                  </p>
                </div>
              ) : query.resultRows.length > 0 ? (
                <div>
                  <h4 className="text-sm font-medium mb-2 text-ctext dark:text-dtext">
                    Result ({query.resultRows.length}{" "}
                    {query.resultRows.length === 1 ? "row" : "rows"})
                  </h4>
                  <div className="overflow-x-auto">
                    <Table>
                      <thead>
                        <tr>
                          {query.resultColumns.map((column) => (
                            <th
                              key={column}
                              className="py-2 text-left text-xs font-medium text-ctext2 dark:text-dtext2 uppercase tracking-wider"
                            >
                              {column}
                            </th>
                          ))}
                        </tr>
                      </thead>
                      <tbody>
                        {query.resultRows.map((row, rowIndex) => (
                          <tr
                            key={rowIndex}
                            className="border-t border-cb dark:border-db"
                          >
                            {row.map((value, colIndex) => (
                              <td key={colIndex} className="py-2 text-sm">
                                {value === null ? (
                                  <span className="text-ctext2 dark:text-dtext2 italic">
                                    null
                                  </span>
                                ) : (
                                  <code className="text-ctext dark:text-dtext">
                                    {JSON.stringify(value, null, 2)}
                                  </code>
                                )}
                              </td>
                            ))}
                          </tr>
                        ))}
                      </tbody>
                    </Table>
                  </div>
                </div>
              ) : (
                <p className="text-sm text-ctext2 dark:text-dtext2">
                  No rows returned
                </p>
              )}
            </div>
          </Card>
        ))
      ) : (
        <p className="text-ctext2 dark:text-dtext2 p-4 bg-cbgs dark:bg-dbgs rounded-sm grow flex items-center justify-center">
          Task empty. Add some queries to see results here.
        </p>
      )}
    </div>
  );
}
