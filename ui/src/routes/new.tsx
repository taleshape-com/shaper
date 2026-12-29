// SPDX-License-Identifier: MPL-2.0

import { z } from "zod";
import {
  createFileRoute,
  isRedirect,
  useNavigate,
  Link,
  redirect,
} from "@tanstack/react-router";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Helmet } from "react-helmet";
import { useAuth, getJwt } from "../lib/auth";
import { Dashboard } from "../components/dashboard";
import { isMac, varsParamSchema, cx } from "../lib/utils";
import { editorStorage } from "../lib/editorStorage";
import { Result } from "../lib/types";
import { Button } from "../components/tremor/Button";
import { useQueryApi } from "../hooks/useQueryApi";
import { MenuProvider } from "../components/providers/MenuProvider";
import { MenuTrigger } from "../components/MenuTrigger";
import { useToast } from "../hooks/useToast";
import { Tooltip } from "../components/tremor/Tooltip";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/tremor/Dialog";
import { RiCodeSSlashFill, RiBarChart2Line, RiArrowRightSLine } from "@remixicon/react";
import { Input } from "../components/tremor/Input";
import { VariablesMenu } from "../components/VariablesMenu";
import { SqlEditor } from "../components/SqlEditor";
import { ResizableEditorPane } from "../components/ResizableEditorPane";
import { PreviewError } from "../components/PreviewError";
import { TaskResults, TaskResult } from "../components/TaskResults";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../components/tremor/Select";
import "../lib/editorInit";
import { getSystemConfig } from "../lib/system";
import { DashboardWrapper } from "../components/DashboardWrapper";
import { EditorLegacySyntaxBanner } from "../components/LegacySyntaxBanner";
import { containsLegacyTypeTagSyntax } from "../lib/legacySyntax";

const defaultDashboardQuery = `SELECT 'Dashboard Title' AS "#section";

SELECT 'Label' AS "#label";
SELECT 'Hello World';

SELECT
  col0 AS "#xaxis",
  col1 AS "#barchart",
FROM (
  VALUES
  (1, 10),
  (2, 20),
  (3, 30),
);`;

const defaultTaskQuery = `-- To schedule a task, start with a #schedule statement that defines when the task runs.
-- Examples:

-- Every hour:
-- SELECT INTERVAL '1h' AS "#schedule";

-- Every day at 1am:
-- SELECT date_trunc('day', now()) + INTERVAL '25h' AS "#schedule";

-- Every Monday at 1am:
-- SELECT date_trunc('week', now()) + INTERVAL '7days 1hour' AS "#schedule";

-- Run once on startup:
-- SELECT 'init' AS "#schedule";
`;

// LocalStorage key for storing the app type preference
const APP_TYPE_STORAGE_KEY = "shaper-new-app-type";

// Utility functions for localStorage
const getStoredAppType = (): "dashboard" | "task" => {
  try {
    const stored = localStorage.getItem(APP_TYPE_STORAGE_KEY);
    return stored === "task" ? "task" : "dashboard";
  } catch {
    return "dashboard";
  }
};

const setStoredAppType = (type: "dashboard" | "task") => {
  try {
    localStorage.setItem(APP_TYPE_STORAGE_KEY, type);
  } catch {
    // Ignore localStorage errors
  }
};

const clearStoredAppType = () => {
  try {
    localStorage.removeItem(APP_TYPE_STORAGE_KEY);
  } catch {
    // Ignore localStorage errors
  }
};

export const Route = createFileRoute("/new")({
  validateSearch: z.object({
    vars: varsParamSchema,
    path: z.string().optional(),
  }),
  beforeLoad: () => {
    const systemConfig = getSystemConfig();
    if (!systemConfig.editEnabled && !systemConfig.customSqlEnabled) {
      throw redirect({ to: "/" });
    }
  },
  component: NewDashboard,
});

function NewDashboard () {
  const { vars, path } = Route.useSearch();
  const auth = useAuth();
  const queryApi = useQueryApi();
  const navigate = useNavigate({ from: "/new" });
  const systemConfig = getSystemConfig();
  const [appType, setAppType] = useState<"dashboard" | "task">(() =>
    systemConfig.editEnabled && systemConfig.tasksEnabled ? getStoredAppType() : "dashboard",
  );
  const [editorQuery, setEditorQuery] = useState(() => {
    const defaultAppType = systemConfig.editEnabled && systemConfig.tasksEnabled ? getStoredAppType() : "dashboard";
    const unsavedContent = typeof window !== "undefined" ? editorStorage.getChanges("new", defaultAppType) : null;
    if (unsavedContent) {
      return unsavedContent;
    }
    return defaultAppType === "task" ? defaultTaskQuery : defaultDashboardQuery;
  });
  const [runningQuery, setRunningQuery] = useState(editorQuery);
  const [prevAppType, setPrevAppType] = useState(appType);

  // Sync state with editorStorage/appType when appType changes in render phase
  if (appType !== prevAppType) {
    setPrevAppType(appType);
    const unsavedContent = typeof window !== "undefined" ? editorStorage.getChanges("new", appType) : null;
    if (unsavedContent) {
      setEditorQuery(unsavedContent);
      setRunningQuery(unsavedContent);
    } else {
      const defaultContent =
        appType === "task" ? defaultTaskQuery : defaultDashboardQuery;
      setEditorQuery(defaultContent);
      setRunningQuery(defaultContent);
    }
  }
  const [creating, setCreating] = useState(false);
  const [previewId, setPreviewId] = useState<string | undefined>(undefined);
  const [taskData, setTaskData] = useState<TaskResult | undefined>(undefined);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const [isPreviewLoading, setIsPreviewLoading] = useState(false);
  const [showCreateDialog, setShowCreateDialog] = useState(false);
  const [showDiscardDialog, setShowDiscardDialog] = useState(false);
  const [dashboardName, setDashboardName] = useState("");
  const [loadStartTime, setLoadStartTime] = useState<number | null>(null);
  const [loadEndTime, setLoadEndTime] = useState<number | null>(null);
  const [unsetVariables, setUnsetVariables] = useState<string[]>([]);
  const [previewLegacyQuery, setPreviewLegacyQuery] = useState<string | null>(null);
  const [lastRunTaskQuery, setLastRunTaskQuery] = useState<string | null>(null);
  const { toast } = useToast();

  const previewDashboard = useCallback(async () => {
    if (!runningQuery.trim()) {
      return;
    }
    setPreviewError(null);
    setPreviewLegacyQuery(null);
    setIsPreviewLoading(true);
    setLoadStartTime(Date.now());
    setLoadEndTime(null);
    try {
      const { id } = await queryApi("dashboards", {
        method: "POST",
        body: {
          path,
          content: runningQuery,
          temporary: true,
        },
      });
      setPreviewId(id);
    } catch (err) {
      setIsPreviewLoading(false);
      if (isRedirect(err)) {
        return navigate(err.options);
      }
      setPreviewError(err instanceof Error ? err.message : "Unknown error");
    }
  }, [queryApi, runningQuery, navigate, path]);

  const runTask = useCallback(async () => {
    setPreviewError(null);
    setLastRunTaskQuery(null);
    setIsPreviewLoading(true);
    try {
      const data = await queryApi("run/task", {
        method: "POST",
        body: {
          content: editorQuery,
        },
      });
      setLastRunTaskQuery(editorQuery);
      setTaskData(data);
    } catch (err) {
      if (isRedirect(err)) {
        return navigate(err.options);
      }
      setPreviewError(err instanceof Error ? err.message : "Unknown error");
    } finally {
      setIsPreviewLoading(false);
    }
  }, [queryApi, editorQuery, navigate]);

  useEffect(() => {
    if (appType === "dashboard") {
      // eslint-disable-next-line react-hooks/set-state-in-effect
      previewDashboard();
    }
  }, [previewDashboard, appType]);

  const handleRun = useCallback(() => {
    if (appType === "task") {
      runTask();
    } else {
      if (isPreviewLoading) {
        return;
      }
      if (editorQuery !== runningQuery) {
        setRunningQuery(editorQuery);
      } else {
        previewDashboard();
      }
    }
  }, [
    editorQuery,
    runningQuery,
    previewDashboard,
    runTask,
    isPreviewLoading,
    appType,
  ]);

  const handleTypeChange = useCallback(
    (newType: string) => {
      const type = newType as "dashboard" | "task";
      setAppType(type);
      setStoredAppType(type);

      // Clear results when switching types
      setPreviewId(undefined);
      setTaskData(undefined);
      setPreviewError(null);
      setUnsetVariables([]);
      setPreviewLegacyQuery(null);
      setLastRunTaskQuery(null);

      // Auto-run dashboard when switching to it
      if (type === "dashboard") {
        setTimeout(() => previewDashboard(), 0);
      }
    },
    [previewDashboard],
  );

  const handleQueryChange = (value: string | undefined) => {
    const newQuery = value || "";
    const currentDefaultQuery =
      appType === "task" ? defaultTaskQuery : defaultDashboardQuery;

    // Save to localStorage
    if (newQuery !== currentDefaultQuery && newQuery.trim() !== "") {
      editorStorage.saveChanges("new", newQuery, appType);
    } else {
      editorStorage.clearChanges("new", appType);
    }
    setEditorQuery(newQuery);
  };

  const handleCreate = useCallback(async () => {
    if (!dashboardName.trim()) {
      return;
    }

    setCreating(true);
    try {
      if (appType === "task") {
        const { id } = await queryApi("tasks", {
          method: "POST",
          body: {
            name: dashboardName,
            content: editorQuery,
            path: path || "/",
          },
        });
        // Clear localStorage after successful save
        editorStorage.clearChanges("new", appType);
        clearStoredAppType(); // Reset the app type preference

        // Navigate to the task edit page
        navigate({
          replace: true,
          to: "/tasks/$id",
          params: { id },
        });
      } else {
        const { id } = await queryApi("dashboards", {
          method: "POST",
          body: {
            name: dashboardName,
            content: editorQuery,
            path: path || "/",
          },
        });
        // Clear localStorage after successful save
        editorStorage.clearChanges("new", appType);
        clearStoredAppType(); // Reset the app type preference

        // Navigate to the dashboard edit page
        navigate({
          replace: true,
          to: "/dashboards/$id/edit",
          params: { id },
          search: () => ({ vars }),
        });
      }
    } catch (err) {
      if (isRedirect(err)) {
        return navigate(err.options);
      }
      toast({
        title: "Error",
        description: err instanceof Error ? err.message : "An error occurred",
        variant: "error",
      });
      setCreating(false);
      setShowCreateDialog(false);
    }
  }, [queryApi, editorQuery, navigate, vars, toast, dashboardName, appType, path, setCreating, setShowCreateDialog]);

  const handleVarsChanged = useCallback(
    (newVars: any) => {
      navigate({
        search: (old: any) => ({
          ...old,
          vars: newVars,
        }),
        resetScroll: false,
        replace: true,
      });
    },
    [navigate],
  );

  const handleDiscardChanges = useCallback(() => {
    const defaultContent =
      appType === "task" ? defaultTaskQuery : defaultDashboardQuery;
    editorStorage.clearChanges("new", appType);
    setEditorQuery(defaultContent);
    setRunningQuery(defaultContent);
    setShowDiscardDialog(false);
    // Clear results when discarding
    setPreviewId(undefined);
    setTaskData(undefined);
    setPreviewError(null);
    setUnsetVariables([]);
    setPreviewLegacyQuery(null);
    setLastRunTaskQuery(null);
  }, [appType, setEditorQuery, setRunningQuery, setShowDiscardDialog, setPreviewId, setTaskData, setPreviewError, setUnsetVariables]);

  // Helper to check if content has been modified
  const hasUnsavedChanges = () => {
    const defaultContent =
      appType === "task" ? defaultTaskQuery : defaultDashboardQuery;
    return editorQuery !== defaultContent;
  };

  const handleError = useCallback((err: Error) => {
    setIsPreviewLoading(false);
    setLoadEndTime(Date.now());
    setPreviewLegacyQuery(null);
    if (isRedirect(err)) {
      navigate(err.options);
    }
  }, [navigate, setIsPreviewLoading, setLoadEndTime]);

  const handleDataChange = useCallback((data: Result) => {
    setIsPreviewLoading(false);
    setLoadEndTime(Date.now());
    setUnsetVariables(data.unsetVariables || []);
    setPreviewLegacyQuery(data.usesLegacySyntax ? runningQuery : null);
  }, [runningQuery, setIsPreviewLoading, setLoadEndTime]);

  const showLegacySyntaxWarning = useMemo(() => {
    if (!systemConfig.typeTagSyntaxEnabled) {
      return false;
    }
    if (containsLegacyTypeTagSyntax(editorQuery)) {
      return true;
    }
    if (appType === "dashboard") {
      return previewLegacyQuery !== null && editorQuery === previewLegacyQuery;
    }
    return (
      lastRunTaskQuery !== null &&
      editorQuery === lastRunTaskQuery &&
      Boolean(taskData?.usesLegacySyntax)
    );
  }, [
    systemConfig.typeTagSyntaxEnabled,
    editorQuery,
    appType,
    previewLegacyQuery,
    lastRunTaskQuery,
    taskData?.usesLegacySyntax,
  ]);

  const loadDuration = useMemo(() => {
    if (!loadStartTime || !loadEndTime) {
      return null;
    }
    return loadEndTime - loadStartTime;
  }, [loadStartTime, loadEndTime]);

  const generateBreadcrumbs = () => {
    const pathParts = (path || "/").split("/").filter((part) => part !== "");
    const breadcrumbs = [];
    breadcrumbs.push({
      name: "Home",
      path: "/",
      isRoot: true,
    });
    let currentPath = "";
    for (let i = 0; i < pathParts.length; i++) {
      currentPath += `/${pathParts[i]}`;
      breadcrumbs.push({
        name: pathParts[i],
        path: currentPath + "/",
        isRoot: false,
      });
    }
    return breadcrumbs;
  };

  return (
    <MenuProvider isNewPage currentPath={path || "/"} appType={appType}>
      <Helmet>
        <title>
          {!systemConfig.editEnabled
            ? "Test SQL"
            : appType === "task"
              ? "New Task"
              : "New Dashboard"}
        </title>
      </Helmet>

      <div className="h-dvh flex flex-col">
        <ResizableEditorPane>
          <div className="flex items-center px-2 border-b border-cb dark:border-none shrink-0">
            <MenuTrigger className="pr-2">
              {appType === "dashboard" && (
                <VariablesMenu
                  onVariablesChange={previewDashboard}
                  unsetVariables={unsetVariables}
                />
              )}
              {appType === "dashboard" && (
                <div className="text-xs text-ctext2 dark:text-dtext2 mt-4 mx-4 opacity-85">
                  {loadDuration ? (
                    <span>
                      Load time:{" "}
                      {loadDuration >= 1000
                        ? `${(loadDuration / 1000).toFixed(2)}s`
                        : `${loadDuration}ms`}
                    </span>
                  ) : (
                    <span>Loading...</span>
                  )}
                </div>
              )}
            </MenuTrigger>

            <div className="flex-grow flex pb-2 pt-2 gap-2 overflow-x-auto">
              <nav className="flex items-center gap-1 font-semibold font-display">
                {generateBreadcrumbs().map((breadcrumb, index) => (
                  <div key={breadcrumb.path} className="flex items-center gap-1">
                    {index > 0 && (
                      <RiArrowRightSLine
                        className="size-4 text-ctext2 dark:text-dtext2"
                        aria-hidden={true}
                      />
                    )}
                    <Link
                      to={"/"}
                      search={
                        breadcrumb.path === "/"
                          ? undefined
                          : { path: breadcrumb.path }
                      }
                      className="hover:text-cprimary dark:hover:text-dprimary transition-colors duration-200 px-2 py-1 -mx-1 rounded whitespace-nowrap"
                    >
                      {breadcrumb.name}
                    </Link>
                  </div>
                ))}
              </nav>
              <h1 className="flex items-center gap-2 font-display">
                <RiArrowRightSLine
                  className="size-4 text-ctext2 dark:text-dtext2 mr-0.5"
                  aria-hidden={true}
                />
                {systemConfig.editEnabled ? (
                  <>
                    New
                    {systemConfig.tasksEnabled ? (
                      <Select value={appType} onValueChange={handleTypeChange}>
                        <SelectTrigger className="w-36">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="dashboard">
                            <RiBarChart2Line
                              className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 mr-1.5"
                              aria-hidden={true}
                            />
                            Dashboard
                          </SelectItem>
                          <SelectItem value="task">
                            <RiCodeSSlashFill
                              className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 mr-2"
                              aria-hidden={true}
                            />
                            Task
                          </SelectItem>
                        </SelectContent>
                      </Select>
                    ) : (
                      " Dashboard"
                    )}
                  </>
                ) : (
                  "Test SQL"
                )}
              </h1>

            </div>

            <Tooltip showArrow={false} asChild content="Discard Changes">
              <Button
                onClick={() => setShowDiscardDialog(true)}
                className={cx("my-2 ml-4", { hidden: !hasUnsavedChanges() })}
                disabled={!hasUnsavedChanges()}
                variant="destructive"
              >
                Discard
              </Button>
            </Tooltip>
            {systemConfig.editEnabled && (
              <Tooltip
                showArrow={false}
                asChild
                content={`Create ${appType === "task" ? "Task" : "Dashboard"}`}
              >
                <Button
                  onClick={() => setShowCreateDialog(true)}
                  disabled={creating}
                  variant="secondary"
                  className={cx("my-2", { "ml-2": hasUnsavedChanges(), "ml-4": !hasUnsavedChanges() })}
                >
                  Create
                </Button>
              </Tooltip>
            )}
            <Tooltip
              showArrow={false}
              asChild
              content={`Press ${isMac() ? "⌘" : "Ctrl"} + Enter to run`}
            >
              <Button
                onClick={handleRun}
                disabled={isPreviewLoading}
                isLoading={isPreviewLoading}
                className={cx("my-2", {
                  "ml-2": systemConfig.editEnabled || hasUnsavedChanges(),
                  "ml-4": !systemConfig.editEnabled && !hasUnsavedChanges(),
                })}
              >
                Run
              </Button>
            </Tooltip>
          </div>

          {showLegacySyntaxWarning && (
            <EditorLegacySyntaxBanner type={appType} />
          )}

          <div className="flex-grow min-h-0">
            <SqlEditor
              onChange={handleQueryChange}
              onRun={handleRun}
              content={editorQuery}
            />
          </div>
        </ResizableEditorPane>

        <DashboardWrapper className="flex-grow min-h-0 overflow-y-auto relative">
          {previewError && <PreviewError>{previewError}</PreviewError>}
          {appType === "dashboard" ? (
            <Dashboard
              id={previewId}
              vars={vars}
              hash={auth.hash}
              getJwt={getJwt}
              onVarsChanged={handleVarsChanged}
              onError={handleError}
              onDataChange={handleDataChange}
              loading={isPreviewLoading}
            />
          ) : (
            <TaskResults data={taskData} loading={isPreviewLoading} />
          )}
        </DashboardWrapper>
      </div>

      <Dialog open={showCreateDialog} onOpenChange={setShowCreateDialog}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {`Create ${appType === "task" ? "Task" : "Dashboard"}`}
            </DialogTitle>
          </DialogHeader>
          <form
            onSubmit={(e) => {
              e.preventDefault();
              handleCreate();
            }}
            className="space-y-4 mt-4"
          >
            <div>
              <Input
                id="dashboardName"
                value={dashboardName}
                onChange={(e) => setDashboardName(e.target.value)}
                placeholder={`Enter a name for the ${appType === "task" ? "task" : "dashboard"}`}
                autoFocus
                required
              />
            </div>
            <DialogFooter>
              <Button
                type="button"
                onClick={() => setShowCreateDialog(false)}
                variant="secondary"
              >
                Cancel
              </Button>
              <Button
                type="submit"
                disabled={creating || !dashboardName.trim()}
                isLoading={creating}
              >
                Create
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <Dialog open={showDiscardDialog} onOpenChange={setShowDiscardDialog}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Discard Changes</DialogTitle>
            <DialogDescription>
              Are you sure you want to discard your changes and reset to the
              default content? This action cannot be undone.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button onClick={() => setShowDiscardDialog(false)}>Cancel</Button>
            <Button variant="destructive" onClick={handleDiscardChanges}>
              Discard
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </MenuProvider>
  );
}
