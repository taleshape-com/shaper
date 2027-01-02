// SPDX-License-Identifier: MPL-2.0

import z from "zod";
import { isRedirect, useRouter } from "@tanstack/react-router";
import {
  createFileRoute,
  Link,
  useNavigate,
} from "@tanstack/react-router";
import { ErrorComponent } from "../components/ErrorComponent";
import type { ErrorComponentProps } from "@tanstack/react-router";
import { DeprecatedSyntaxSummary, IApp } from "../lib/types";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeaderCell,
  TableRoot,
  TableRow,
} from "../components/tremor/Table";
import {
  RiAddFill,
  RiLayoutFill,
  RiGlobalLine,
  RiCodeSSlashFill,
  RiFileCodeLine,
  RiBarChart2Line,
  RiUserSharedLine,
  RiFolderFill,
  RiArrowRightSLine,
  RiDeleteBinLine,
  RiPencilLine,
  RiArrowDownSLine,
  RiArrowUpSLine,
  RiFolderAddLine,
  RiAlertLine,
  RiDraggable,
} from "@remixicon/react";

import { useQueryApi } from "../hooks/useQueryApi";
import { MenuProvider } from "../components/providers/MenuProvider";
import { MenuTrigger } from "../components/MenuTrigger";
import { Button } from "../components/tremor/Button";
import { Tooltip } from "../components/tremor/Tooltip";
import { Input } from "../components/tremor/Input";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../components/tremor/Dialog";
import { useToast } from "../hooks/useToast";
import { RelativeDate } from "../components/RelativeDate";
import { cx } from "../lib/utils";
import { getSystemConfig } from "../lib/system";
import { AppsLegacySyntaxBanner } from "../components/LegacySyntaxBanner";
import { clearLegacySyntaxBannerDismissal } from "../lib/legacySyntax";
import {
  DropTargetInfo,
  getFolderTargetPath,
  normalizeFolderPath,
  validateDropTarget,
} from "../lib/folderDragUtils";
import { useFolderTouchDrag } from "../hooks/useFolderTouchDrag";

type DashboardListResponse = {
  apps: IApp[];
  deprecatedSyntax?: DeprecatedSyntaxSummary;
};

export const Route = createFileRoute("/")({
  validateSearch: z.object({
    sort: z.enum(["name", "created", "updated"]).optional(),
    order: z.enum(["asc", "desc"]).optional(),
    path: z.string().optional(),
  }),
  loaderDeps: ({ search: { sort, order, path } }) => ({
    sort,
    order,
    path,
  }),
  loader: async ({
    context: { queryApi },
    deps: { sort = "name", order = "asc", path },
  }) => {
    const params = new URLSearchParams();
    if (sort) params.set("sort", sort);
    if (order) params.set("order", order);
    if (path) params.set("path", path);
    params.set("include_deprecated_summary", "true");

    return queryApi(`apps?${params.toString()}`).then(
      (fetchedData: DashboardListResponse) => {
        return fetchedData;
      },
    );
  },
  errorComponent: DashboardErrorComponent as any,
  component: Index,
});

function DashboardErrorComponent ({ error }: ErrorComponentProps) {
  return <ErrorComponent error={error} />;
}

function Index () {
  const data = Route.useLoaderData();
  const { sort, order, path = "/" } = Route.useSearch();
  const navigate = useNavigate({ from: "/" });
  const queryApi = useQueryApi();
  const router = useRouter();
  const { toast } = useToast();
  const [deleteDialog, setDeleteDialog] = useState<IApp | null>(null);
  const [folderDialog, setFolderDialog] = useState(false);
  const [folderName, setFolderName] = useState("");
  const [renameDialog, setRenameDialog] = useState<IApp | null>(null);
  const [renameName, setRenameName] = useState("");
  const [draggedItem, setDraggedItem] = useState<IApp | null>(null);
  const [dragOverTarget, setDragOverTarget] = useState<string | null>(null);
  const tableRootRef = useRef<HTMLDivElement | null>(null);
  const editEnabled = getSystemConfig().editEnabled;

  useEffect(() => {
    if (data && !data.deprecatedSyntax) {
      clearLegacySyntaxBannerDismissal();
    }
  }, [data]);

  const handleSort = (field: "name" | "created" | "updated") => {
    const newOrder =
      field === (sort ?? "name")
        ? (order ?? "asc") === "asc"
          ? "desc"
          : "asc"
        : field === "name"
          ? "asc"
          : "desc";

    navigate({
      search: (prev) => ({
        ...prev,
        sort: field === "name" ? undefined : field,
        order: field === "name" && newOrder === "asc" ? undefined : newOrder,
      }),
    });
  };

  const renderSortIcon = (field: "name" | "created" | "updated") => {
    if (field !== (sort ?? "name")) return null;
    return (order ?? "asc") === "asc" ? (
      <RiArrowDownSLine className="inline size-4" />
    ) : (
      <RiArrowUpSLine className="inline size-4 -mt-1" />
    );
  };

  const handleDelete = async (app: IApp) => {
    try {
      const endpoint =
        app.type === "dashboard"
          ? `dashboards/${app.id}`
          : app.type === "_folder"
            ? `folders/${app.id}`
            : `tasks/${app.id}`;

      await queryApi(endpoint, {
        method: "DELETE",
      });
      router.invalidate();

      const successMessage =
        app.type === "dashboard"
          ? "Dashboard deleted successfully"
          : app.type === "_folder"
            ? "Folder deleted successfully"
            : "Task deleted successfully";

      toast({
        title: "Success",
        description: successMessage,
      });
    } catch (err) {
      if (isRedirect(err)) {
        return navigate(err.options);
      }
      toast({
        title: "Error",
        description: err instanceof Error ? err.message : "Unknown error",
        variant: "error",
      });
    }
  };

  const handleCreateFolder = async () => {
    if (!folderName.trim()) {
      toast({
        title: "Error",
        description: "Folder name is required",
        variant: "error",
      });
      return;
    }

    if (folderName.includes("/")) {
      toast({
        title: "Error",
        description: "Folder name cannot contain slashes",
        variant: "error",
      });
      return;
    }

    try {
      await queryApi("folders", {
        method: "POST",
        body: {
          name: folderName.trim(),
          path,
        },
      });
      setFolderDialog(false);
      setFolderName("");
      toast({
        title: "Success",
        description: "Folder created successfully",
      });
      // Refresh the list to show the new folder
      router.invalidate();
    } catch (err) {
      if (isRedirect(err)) {
        return navigate(err.options);
      }

      let errorMessage = "Unknown error";
      if (err instanceof Error) {
        errorMessage = err.message;
        // Check if it's a duplicate folder error
        if (errorMessage.includes("already exists")) {
          errorMessage = `A folder with the name "${folderName.trim()}" already exists in this location. Please choose a different name.`;
        }
      }

      toast({
        title: "Error",
        description: errorMessage,
        variant: "error",
      });
    }
  };

  const handleRenameFolder = async () => {
    if (!renameDialog || !renameName.trim()) {
      toast({
        title: "Error",
        description: "Folder name is required",
        variant: "error",
      });
      return;
    }

    if (renameName.includes("/")) {
      toast({
        title: "Error",
        description: "Folder name cannot contain slashes",
        variant: "error",
      });
      return;
    }

    try {
      await queryApi(`folders/${renameDialog.id}/name`, {
        method: "POST",
        body: {
          name: renameName.trim(),
        },
      });
      setRenameDialog(null);
      setRenameName("");
      toast({
        title: "Success",
        description: "Folder renamed successfully",
      });
      // Refresh the list to show the updated folder name
      router.invalidate();
    } catch (err) {
      if (isRedirect(err)) {
        return navigate(err.options);
      }

      let errorMessage = "Unknown error";
      if (err instanceof Error) {
        errorMessage = err.message;
        // Check if it's a duplicate folder error
        if (errorMessage.includes("already exists")) {
          errorMessage = `A folder with the name "${renameName.trim()}" already exists in this location. Please choose a different name.`;
        }
      }

      toast({
        title: "Error",
        description: errorMessage,
        variant: "error",
      });
    }
  };

  const generateBreadcrumbs = () => {
    const pathParts = path.split("/").filter((part) => part !== "");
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

  const performDrop = useCallback(
    async (item: IApp, target: DropTargetInfo) => {
      const validation = validateDropTarget(item, target);
      if (!validation.valid) {
        toast({
          title: "Error",
          description: validation.reason,
          variant: "error",
        });
        setDraggedItem(null);
        setDragOverTarget(null);
        return;
      }

      setDraggedItem(null);
      setDragOverTarget(null);

      try {
        const requestBody = {
          apps: item.type !== "_folder" ? [item.id] : [],
          folders: item.type === "_folder" ? [item.id] : [],
          path: target.path,
        };

        await queryApi("move", {
          method: "POST",
          body: requestBody,
        });

        toast({
          title: "Success",
          description: `"${item.name}" moved to ${target.path}`,
        });

        // Refresh the list
        router.invalidate();
      } catch (err) {
        if (isRedirect(err)) {
          return navigate(err.options);
        }

        toast({
          title: "Error",
          description: err instanceof Error ? err.message : "Unknown error",
          variant: "error",
        });
      }
    },
    [navigate, queryApi, router, toast],
  );

  const handleTouchDragStart = useCallback((item: IApp) => {
    setDraggedItem(item);
  }, []);

  const handleTouchDragOverChange = useCallback((targetPath: string | null) => {
    setDragOverTarget(targetPath);
  }, []);

  const handleTouchDragEnd = useCallback(() => {
    setDraggedItem(null);
    setDragOverTarget(null);
  }, []);

  const {
    touchDraggedItem,
    ghostRef,
    isTouchDragActive,
    handleRowTouchStart,
    handleHandleTouchStart,
  } = useFolderTouchDrag({
    enabled: editEnabled,
    scrollContainerRef: tableRootRef,
    onDragStart: handleTouchDragStart,
    onDragOverChange: handleTouchDragOverChange,
    onDrop: performDrop,
    onDragEnd: handleTouchDragEnd,
  });

  const handleDragStart = (e: React.DragEvent, item: IApp) => {
    if (isTouchDragActive()) {
      e.preventDefault();
      return;
    }

    setDraggedItem(item);
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData("text/plain", ""); // Required for some browsers

    // Create custom drag image showing the whole row
    const draggedRow = e.currentTarget as HTMLElement;
    const originalTable = draggedRow.closest("table") as HTMLTableElement;

    // Create a complete table structure for the drag image
    const dragTable = document.createElement("table");
    const dragTbody = document.createElement("tbody");
    const clonedRow = draggedRow.cloneNode(true) as HTMLElement;

    // Copy table styling and structure
    dragTable.className = originalTable.className;
    dragTable.style.position = "absolute";
    dragTable.style.top = "-9999px";
    dragTable.style.left = "-9999px";
    dragTable.style.width = originalTable.offsetWidth + "px";
    dragTable.style.backgroundColor = "var(--shaper-background-color-secondary)";
    dragTable.style.border = "1px solid var(--shaper-background-color-alternate)";
    dragTable.style.borderRadius = "4px";
    dragTable.style.opacity = "0.9";
    dragTable.style.transform = "rotate(1deg)";
    dragTable.style.boxShadow = "0 4px 12px rgba(0, 0, 0, 0.15)";
    dragTable.style.borderCollapse = "separate";
    dragTable.style.borderSpacing = "0";

    // Add dark mode styles
    if (document.documentElement.classList.contains("dark")) {
      dragTable.style.backgroundColor =
        "var(--shaper-dark-mode-background-color-secondary)";
      dragTable.style.borderColor =
        "var(--shaper-dark-mode-background-color-alternate)";
    }

    // Copy column widths from original table
    const originalCells = draggedRow.querySelectorAll("td");
    const clonedCells = clonedRow.querySelectorAll("td");
    originalCells.forEach((originalCell, index) => {
      if (clonedCells[index]) {
        (clonedCells[index] as HTMLElement).style.width =
          originalCell.offsetWidth + "px";
      }
    });

    // Assemble the drag table
    dragTbody.appendChild(clonedRow);
    dragTable.appendChild(dragTbody);

    // Append to body temporarily
    document.body.appendChild(dragTable);

    // Set the custom drag image
    e.dataTransfer.setDragImage(
      dragTable,
      originalTable.offsetWidth / 2,
      draggedRow.offsetHeight / 2,
    );

    // Clean up the clone after a short delay
    setTimeout(() => {
      if (document.body.contains(dragTable)) {
        document.body.removeChild(dragTable);
      }
    }, 0);
  };

  const handleDragEnd = () => {
    setDraggedItem(null);
    setDragOverTarget(null);
  };

  const handleDragOver = (
    e: React.DragEvent,
    targetPath: string,
    targetItem?: IApp,
  ) => {
    if (!draggedItem) return;

    e.preventDefault();

    const validation = validateDropTarget(draggedItem, {
      path: targetPath,
      itemId: targetItem?.id,
      itemType: targetItem?.type,
    });

    if (!validation.valid) {
      e.dataTransfer.dropEffect = "none";
      return;
    }

    e.dataTransfer.dropEffect = "move";
    setDragOverTarget(targetPath);
  };

  const handleDragLeave = (e: React.DragEvent, targetPath: string) => {
    if (
      e.relatedTarget &&
      e.currentTarget.contains(e.relatedTarget as Node)
    ) {
      return;
    }
    setDragOverTarget((prev) => (prev === targetPath ? null : prev));
  };

  const handleDrop = async (
    e: React.DragEvent,
    targetPath: string,
    targetItem?: IApp,
  ) => {
    e.preventDefault();

    if (!draggedItem) return;

    await performDrop(draggedItem, {
      path: targetPath,
      itemId: targetItem?.id,
      itemType: targetItem?.type,
    });
  };

  if (!data) {
    return <div className="p-2">Loading...</div>;
  }

  return (
    <MenuProvider isHome currentPath={path}>
      <title>Browse</title>
      <meta
        name="description"
        content="Show a list of all dashboards and tasks"
      />

      <div className="pb-3 h-dvh flex flex-col">
        <div className="flex pl-1 pr-1 md:px-2 shrink-0">
          <MenuTrigger className="pr-1.5 py-3 ml-1" />
          <div className="grow flex pb-3 pt-2.5 gap-2 overflow-x-auto">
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
                    className={cx(
                      "hover:text-cprimary dark:hover:text-dprimary transition-colors duration-200 px-2 py-1 -mx-1 rounded-sm",
                      "whitespace-nowrap",
                      {
                        "outline-2 outline-dashed -outline-offset-2 outline-cprimary dark:outline-dprimary":
                          dragOverTarget === breadcrumb.path,
                        "bg-cbga dark:bg-dbga":
                          draggedItem != null &&
                          normalizeFolderPath(draggedItem.path) !== breadcrumb.path,
                      },
                    )}
                    onDragOver={(e) => editEnabled && handleDragOver(e, breadcrumb.path)}
                    onDragLeave={(e) => handleDragLeave(e, breadcrumb.path)}
                    onDrop={(e) => editEnabled && handleDrop(e, breadcrumb.path)}
                    data-drop-target="true"
                    data-target-path={breadcrumb.path}
                  >
                    {breadcrumb.name}
                  </Link>
                </div>
              ))}
            </nav>
          </div>
          {editEnabled && (
            <div className="flex">
              <Tooltip showArrow={false} content="New Folder">
                <Button
                  variant="secondary"
                  className="py-2 px-2.5"
                  onClick={() => setFolderDialog(true)}
                >
                  <RiFolderAddLine
                    className="size-4 shrink-0"
                    aria-hidden={true}
                  />
                </Button>
              </Tooltip>
            </div>
          )}
        </div>

        {data.deprecatedSyntax && (
          <AppsLegacySyntaxBanner summary={data.deprecatedSyntax} />
        )}

        <div className="bg-cbgs dark:bg-dbgs rounded-md shadow-sm grow min-h-0 md:mt-2 md:mx-3 md:p-3">
          {data.apps.length === 0 ? (
            <div className="h-full flex flex-col items-center justify-center">
              <RiLayoutFill
                className="mx-auto size-9 fill-ctext dark:fill-dtext"
                aria-hidden={true}
              />
              <p className="mt-2 mb-3 font-medium text-ctext dark:text-dtext">
                {editEnabled
                  ? getSystemConfig().tasksEnabled ? "Create a dashboard or task" : "Create a dashboard"
                  : "System is set to read-only. Create a first dashboard or task as file, deploy them and they will show up here."}
              </p>
              {editEnabled ? (
                <Link to="/new" search={{ path }}>
                  <Button>
                    <RiAddFill
                      className="-ml-1 mr-0.5 size-5 shrink-0"
                      aria-hidden={true}
                    />
                    New
                  </Button>
                </Link>
              ) : getSystemConfig().customSqlEnabled && (
                <Link to="/new" search={{ path }}>
                  <Button variant="secondary">
                    <RiCodeSSlashFill
                      className="-ml-1 mr-1.5 size-4 shrink-0"
                      aria-hidden={true}
                    />
                    Test SQL
                  </Button>
                </Link>
              )}
            </div>
          ) : (
            <TableRoot ref={tableRootRef} className="h-full overflow-y-auto">
              <Table>
                <TableHead>
                  <TableRow className="bg-cbgs dark:bg-dbgs">
                    {editEnabled && (
                      <TableHeaderCell
                        className="w-10 p-0! pl-2!"
                        aria-hidden={true}
                      />
                    )}
                    <TableHeaderCell className="text-ctext dark:text-dtext">
                      Type
                    </TableHeaderCell>
                    <TableHeaderCell
                      onClick={() => handleSort("name" as const)}
                      className="text-ctext dark:text-dtext cursor-pointer hover:underline"
                    >
                      Name {renderSortIcon("name")}
                    </TableHeaderCell>
                    <TableHeaderCell
                      className="text-ctext dark:text-dtext hidden md:table-cell cursor-pointer hover:underline"
                      onClick={() => handleSort("created" as const)}
                    >
                      Created {renderSortIcon("created")}
                    </TableHeaderCell>
                    <TableHeaderCell
                      className="text-ctext dark:text-dtext hidden md:table-cell cursor-pointer hover:underline"
                      onClick={() => handleSort("updated" as const)}
                    >
                      Updated {renderSortIcon("updated")}
                    </TableHeaderCell>
                    <TableHeaderCell className="text-ctext dark:text-dtext  w-16"></TableHeaderCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {data.apps.map((app) => {
                    const folderTargetPath =
                      app.type === "_folder" ? getFolderTargetPath(app) : "";
                    return (
                      <TableRow
                        key={app.id}
                        className={cx(
                          "group",
                          {
                            "[-webkit-touch-callout:none] select-none": editEnabled,
                            "opacity-50": draggedItem?.id === app.id,
                            "outline-2 outline-dashed outline-cprimary dark:outline-dprimary -outline-offset-2":
                              app.type === "_folder" &&
                              folderTargetPath === dragOverTarget,
                            "bg-cbga dark:bg-dbga [tbody_&]:odd:bg-cbga [tbody_&]:odd:dark:bg-dbga":
                              draggedItem != null &&
                              app.type === "_folder" &&
                              draggedItem.id !== app.id,
                          },
                        )}
                        draggable={editEnabled}
                        onDragStart={(e) => editEnabled && handleDragStart(e, app)}
                        onDragEnd={handleDragEnd}
                        onTouchStart={(e) => editEnabled && handleRowTouchStart(e, app)}
                        {...(app.type === "_folder"
                          ? {
                            onDragOver: (e: React.DragEvent) =>
                              editEnabled &&
                              handleDragOver(e, folderTargetPath, app),
                            onDragLeave: (e: React.DragEvent) =>
                              handleDragLeave(e, folderTargetPath),
                            onDrop: (e: React.DragEvent) =>
                              editEnabled &&
                              handleDrop(e, folderTargetPath, app),
                            "data-drop-target": "true",
                            "data-target-path": folderTargetPath,
                            "data-target-id": app.id,
                            "data-target-type": app.type,
                          }
                          : {})}
                      >
                        {editEnabled && (
                          <TableCell className="w-10 p-0! pl-2!">
                            <span
                              data-drag-handle="true"
                              aria-hidden={true}
                              onTouchStart={(e) => handleHandleTouchStart(e, app)}
                              className="flex items-center justify-center py-4 px-2.5 cursor-grab active:cursor-grabbing touch-none select-none text-ctext2/60 dark:text-dtext2/60 hover:text-ctext dark:hover:text-dtext"
                            >
                              <RiDraggable
                                className="size-4 shrink-0"
                                aria-hidden={true}
                              />
                            </span>
                          </TableCell>
                        )}
                        <TableCell className="font-medium text-ctext dark:text-dtext p-0! group-hover:underline">
                          {app.type === "_folder" ? (
                            <Link
                              to={"/"}
                              search={{ path: folderTargetPath }}
                              draggable={false}
                              className="p-4 block w-full text-left rounded-sm transition-colors duration-200"
                            >
                              <Tooltip
                                showArrow={false}
                                content={
                                  <span className="capitalize">{app.type}</span>
                                }
                              >
                                <RiFolderFill
                                  className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1"
                                  aria-hidden={true}
                                />
                              </Tooltip>
                            </Link>
                          ) : (
                            <Link
                              to={
                                app.type === "dashboard"
                                  ? "/dashboards/$id"
                                  : "/tasks/$id"
                              }
                              params={{ id: app.id }}
                              draggable={false}
                              className="p-4 block"
                            >
                              <Tooltip
                                showArrow={false}
                                content={
                                  <span className="capitalize">{app.type}</span>
                                }
                              >
                                {app.type === "dashboard" ? (
                                  <RiBarChart2Line
                                    className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1"
                                    aria-hidden={true}
                                  />
                                ) : (
                                  <RiCodeSSlashFill
                                    className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1"
                                    aria-hidden={true}
                                  />
                                )}
                              </Tooltip>
                            </Link>
                          )}
                        </TableCell>
                        <TableCell className="font-medium text-ctext dark:text-dtext p-0!">
                          {app.type === "_folder" ? (
                            <Link
                              to={"/"}
                              search={{ path: folderTargetPath }}
                              draggable={false}
                              className="p-4 block w-full text-left rounded-sm transition-colors duration-200"
                            >
                              <span className="group-hover:underline">
                                {app.name}
                              </span>
                            </Link>
                          ) : (
                            <Link
                              to={
                                app.type === "dashboard"
                                  ? "/dashboards/$id"
                                  : "/tasks/$id"
                              }
                              params={{ id: app.id }}
                              draggable={false}
                              className="p-4 block"
                            >
                              <span className="group-hover:underline">
                                {app.name}
                              </span>
                              {app.type === "task" ? (
                                app.taskInfo &&
                                (!(app.taskInfo.lastRunSuccess ?? true) ? (
                                  <RuntimeTooltip
                                    lastRunAt={app.taskInfo.lastRunAt}
                                    nextRunAt={app.taskInfo.nextRunAt}
                                    nextRunType={app.taskInfo.nextRunType}
                                  >
                                    <span className="bg-cerr dark:bg-derr text-ctextb dark:text-dtextb text-xs rounded-sm p-1 ml-2 opacity-60 group-hover:opacity-100 transition-opacity duration-200">
                                      Task Error
                                    </span>
                                  </RuntimeTooltip>
                                ) : (
                                  app.taskInfo.nextRunType === "init" ? (
                                    <RuntimeTooltip
                                      lastRunAt={app.taskInfo.lastRunAt}
                                      nextRunType={app.taskInfo.nextRunType}
                                    >
                                      <span className="bg-cprimary dark:bg-dprimary text-ctextb dark:text-dtextb text-xs rounded-sm p-1 ml-2 opacity-60 group-hover:opacity-100 transition-opacity duration-200">
                                        Init Task
                                      </span>
                                    </RuntimeTooltip>
                                  ) : app.taskInfo.nextRunAt != null && (
                                    <RuntimeTooltip
                                      lastRunAt={app.taskInfo.lastRunAt}
                                    >
                                      <span className="bg-cprimary dark:bg-dprimary text-ctextb dark:text-dtextb text-xs rounded-sm p-1 ml-2 opacity-60 group-hover:opacity-100 transition-opacity duration-200">
                                        Next Run:{" "}
                                        <RelativeDate
                                          refresh
                                          date={new Date(app.taskInfo.nextRunAt)}
                                        />
                                      </span>
                                    </RuntimeTooltip>
                                  )
                                ))
                              ) : app.visibility === "public" ? (
                                <Tooltip
                                  showArrow={false}
                                  content="This dashboard is public"
                                >
                                  <RiGlobalLine className="size-4 inline-block ml-2 -mt-0.5 fill-ctext dark:fill-dtext" />
                                </Tooltip>
                              ) : (
                                app.visibility === "password-protected" && (
                                  <Tooltip
                                    showArrow={false}
                                    content={
                                      "This dashboard has a share link protected with a password"
                                    }
                                  >
                                    <RiUserSharedLine className="size-4 inline-block ml-2 -mt-0.5 fill-ctext dark:fill-dtext" />
                                  </Tooltip>
                                )
                              )}
                              {app.legacySyntax && (
                                <Tooltip
                                  showArrow={false}
                                  content="Uses deprecated ::TYPE / ::SCHEDULE / BOXPLOT() syntax. Migrate to #tag syntax before v1.0."
                                >
                                  <RiAlertLine
                                    className="size-4 inline-block ml-2 -mt-0.5 text-yellow-600 dark:text-yellow-500"
                                    aria-label="Uses deprecated SQL syntax"
                                  />
                                </Tooltip>
                              )}
                            </Link>
                          )}
                        </TableCell>
                        <TableCell className="hidden md:table-cell text-ctext2 dark:text-dtext2 p-0">
                          {app.type === "_folder" ? (
                            <Link
                              to={"/"}
                              search={{ path: folderTargetPath }}
                              draggable={false}
                              className="p-4 block w-full text-left rounded-sm transition-colors duration-200"
                            >
                              <Tooltip
                                showArrow={false}
                                content={new Date(app.createdAt).toLocaleString()}
                              >
                                {new Date(app.createdAt).toLocaleDateString()}
                              </Tooltip>
                            </Link>
                          ) : (
                            <Link
                              to={
                                app.type === "dashboard"
                                  ? "/dashboards/$id"
                                  : "/tasks/$id"
                              }
                              params={{ id: app.id }}
                              draggable={false}
                              className="block p-4"
                            >
                              <Tooltip
                                showArrow={false}
                                content={new Date(app.createdAt).toLocaleString()}
                              >
                                {new Date(app.createdAt).toLocaleDateString()}
                              </Tooltip>
                            </Link>
                          )}
                        </TableCell>
                        <TableCell className="hidden md:table-cell text-ctext2 dark:text-dtext2 p-0">
                          {app.type === "_folder" ? (
                            <Link
                              to={"/"}
                              search={{ path: folderTargetPath }}
                              draggable={false}
                              className="p-4 block w-full text-left rounded-sm transition-colors duration-200"
                            >
                              <Tooltip
                                showArrow={false}
                                content={new Date(app.updatedAt).toLocaleString()}
                              >
                                {new Date(app.updatedAt).toLocaleDateString()}
                              </Tooltip>
                            </Link>
                          ) : (
                            <Link
                              to={
                                app.type === "dashboard"
                                  ? "/dashboards/$id"
                                  : "/tasks/$id"
                              }
                              params={{ id: app.id }}
                              draggable={false}
                              className="block p-4"
                            >
                              <Tooltip
                                showArrow={false}
                                content={new Date(app.updatedAt).toLocaleString()}
                              >
                                {new Date(app.updatedAt).toLocaleDateString()}
                              </Tooltip>
                            </Link>
                          )}
                        </TableCell>
                        <TableCell className="text-right">
                          <div className="flex gap-4 justify-end" data-no-drag>
                            {editEnabled ? (
                              <>
                                {app.type === "_folder" ? (
                                  <button
                                    onClick={() => {
                                      setRenameDialog(app);
                                      setRenameName(app.name);
                                    }}
                                  >
                                    <Tooltip showArrow={false} content="Rename">
                                      <RiPencilLine className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 hover:fill-cprimary dark:hover:fill-dprimary transition-colors duration-200" />
                                    </Tooltip>
                                  </button>
                                ) : (
                                  <Link
                                    to={
                                      app.type === "dashboard"
                                        ? "/dashboards/$id/edit"
                                        : "/tasks/$id"
                                    }
                                    params={{ id: app.id }}
                                    className={cx(
                                      "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext",
                                      "hover:underline transition-colors duration-200",
                                    )}
                                  >
                                    <Tooltip showArrow={false} content="Edit">
                                      <RiPencilLine className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 hover:fill-cprimary dark:hover:fill-dprimary transition-colors duration-200" />
                                    </Tooltip>
                                  </Link>
                                )}
                                <button
                                  onClick={() => {
                                    setDeleteDialog(app);
                                  }}
                                >
                                  <Tooltip showArrow={false} content="Delete">
                                    <RiDeleteBinLine
                                      className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 hover:fill-cerr dark:hover:fill-derr transition-colors duration-200"
                                      aria-hidden={true}
                                    />
                                  </Tooltip>
                                </button>
                              </>
                            ) : getSystemConfig().customSqlEnabled && app.type === "dashboard" && (
                              <Link
                                to="/dashboards/$id/edit"
                                params={{ id: app.id }}
                                className={cx(
                                  "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext",
                                  "hover:underline transition-colors duration-200",
                                )}
                              >
                                <Tooltip showArrow={false} content="View SQL">
                                  <RiFileCodeLine className="size-5 fill-ctext2 dark:fill-dtext2 inline -mt-1 hover:fill-cprimary dark:hover:fill-dprimary transition-colors duration-200" />
                                </Tooltip>
                              </Link>
                            )}
                          </div>
                        </TableCell>
                      </TableRow>
                    );
                  })}
                </TableBody>
              </Table>
            </TableRoot>
          )}
        </div>
      </div>

      {touchDraggedItem && (
        <div
          ref={ghostRef}
          aria-hidden={true}
          className="pointer-events-none fixed left-0 top-0 z-50 flex items-center gap-2 max-w-[260px] rounded-md border border-cprimary dark:border-dprimary bg-cbgs dark:bg-dbgs px-3 py-2 text-sm font-medium text-ctext dark:text-dtext shadow-lg opacity-95"
        >
          {touchDraggedItem.type === "_folder" ? (
            <RiFolderFill
              className="size-4 shrink-0 fill-ctext2 dark:fill-dtext2"
              aria-hidden={true}
            />
          ) : touchDraggedItem.type === "dashboard" ? (
            <RiBarChart2Line
              className="size-4 shrink-0 fill-ctext2 dark:fill-dtext2"
              aria-hidden={true}
            />
          ) : (
            <RiCodeSSlashFill
              className="size-4 shrink-0 fill-ctext2 dark:fill-dtext2"
              aria-hidden={true}
            />
          )}
          <span className="truncate">{touchDraggedItem.name}</span>
        </div>
      )}

      <Dialog
        open={deleteDialog !== null}
        onOpenChange={(open) => !open && setDeleteDialog(null)}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Confirm Deletion</DialogTitle>
            <DialogDescription>
              {deleteDialog &&
                (deleteDialog.type === "dashboard"
                  ? "Are you sure you want to delete the dashboard \"%%\"?"
                  : deleteDialog.type === "_folder"
                    ? "Are you sure you want to delete the folder \"%%\" and all its contents?"
                    : "Are you sure you want to delete the task \"%%\"?"
                ).replace("%%", deleteDialog.name)}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button onClick={() => setDeleteDialog(null)} variant="secondary">
              Cancel
            </Button>
            <Button
              variant="destructive"
              onClick={() => {
                if (deleteDialog) {
                  handleDelete(deleteDialog);
                  setDeleteDialog(null);
                }
              }}
            >
              Delete
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog
        open={folderDialog}
        onOpenChange={(open) => !open && setFolderDialog(false)}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Create New Folder</DialogTitle>
          </DialogHeader>
          <Input
            placeholder="Folder Name"
            onChange={(e) => setFolderName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                handleCreateFolder();
              }
            }}
            autoFocus
          />
          <DialogFooter>
            <Button onClick={() => setFolderDialog(false)} variant="secondary">
              Cancel
            </Button>
            <Button onClick={handleCreateFolder}>Create Folder</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog
        open={!!renameDialog}
        onOpenChange={(open) => !open && setRenameDialog(null)}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Rename Folder</DialogTitle>
          </DialogHeader>
          <Input
            placeholder="Folder Name"
            value={renameName}
            onChange={(e) => setRenameName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                handleRenameFolder();
              }
            }}
            autoFocus
          />
          <DialogFooter>
            <Button onClick={() => setRenameDialog(null)} variant="secondary">
              Cancel
            </Button>
            <Button onClick={handleRenameFolder}>Rename Folder</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </MenuProvider>
  );
}

function RuntimeTooltip ({
  lastRunAt,
  nextRunAt,
  nextRunType,
  children,
}: {
  lastRunAt?: number | string;
  nextRunAt?: number | string;
  nextRunType?: string;
  children?: React.ReactNode;
}) {
  if (lastRunAt == null && nextRunAt == null && nextRunType !== "init") { return children; }
  const tooltipContent = (
    <>
      {lastRunAt != null && (
        <>
          Last Run: <RelativeDate refresh date={new Date(lastRunAt)} />
        </>
      )}
      {nextRunType === "init" ? (
        <>
          {lastRunAt != null && <br />}
          Next Run: Run on startup
        </>
      ) : (
        nextRunAt != null && (
          <>
            {lastRunAt != null && <br />}
            Next Run: <RelativeDate refresh date={new Date(nextRunAt)} />
          </>
        )
      )}
    </>
  );
  return (
    <Tooltip showArrow={false} content={tooltipContent}>
      {children}
    </Tooltip>
  );
}
