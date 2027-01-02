// Tremor Dialog [v0.0.1]

import * as DialogPrimitives from "@radix-ui/react-dialog";
import React from "react";

import { cx, focusRing } from "../../lib/utils";

const DialogModalContext = React.createContext<boolean>(true);

const Dialog = ({
  modal = true,
  ...props
}: React.ComponentPropsWithoutRef<typeof DialogPrimitives.Root>) => {
  return (
    <DialogModalContext.Provider value={modal}>
      <DialogPrimitives.Root modal={modal} {...props} />
    </DialogModalContext.Provider>
  );
};
Dialog.displayName = "Dialog";

const DialogTrigger = DialogPrimitives.Trigger;

DialogTrigger.displayName = "DialogTrigger";

const DialogClose = DialogPrimitives.Close;

DialogClose.displayName = "DialogClose";

const DialogPortal = DialogPrimitives.Portal;

DialogPortal.displayName = "DialogPortal";

const dialogOverlayClassName = cx(
  // base
  "fixed inset-0 z-50 overflow-y-auto",
  // background color
  "bg-black/55",
  // transition
  "data-[state=open]:animate-dialogOverlayShow",
);

const DialogOverlay = React.forwardRef<
  React.ElementRef<typeof DialogPrimitives.Overlay>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitives.Overlay>
>(({ className, ...props }, forwardedRef) => {
  return (
    <DialogPrimitives.Overlay
      ref={forwardedRef}
      className={cx(dialogOverlayClassName, className)}
      {...props}
    />
  );
});

DialogOverlay.displayName = "DialogOverlay";

interface DialogContentProps
  extends React.ComponentPropsWithoutRef<typeof DialogPrimitives.Content> {
  container?: HTMLElement | null;
}

const DialogContent = React.forwardRef<
  React.ElementRef<typeof DialogPrimitives.Content>,
  DialogContentProps
>(({ className, container: customContainer, ...props }, forwardedRef) => {
  const modal = React.useContext(DialogModalContext);
  const isEmbedded =
    typeof document !== "undefined" &&
    Boolean(
      document.querySelector(".shaper-scope") &&
        document.querySelector(".shaper-scope") !==
          document.querySelector("html"),
    );
  const container =
    customContainer !== undefined
      ? customContainer
      : isEmbedded
        ? (document.querySelector(".shaper-scope") as HTMLElement)
        : typeof document !== "undefined"
          ? document.body
          : undefined;
  const isScoped =
    isEmbedded ||
    (container != null &&
      container !== (typeof document !== "undefined" ? document.body : null));

  const content = (
    <DialogPrimitives.Content
      ref={forwardedRef}
      className={cx(
        // base
        isScoped ? "absolute" : "fixed",
        "left-1/2 top-1/2 z-50 w-[95vw] max-w-lg max-h-[90vh] -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-md p-6 space-y-4",
        // background color
        "bg-cbg dark:bg-dbg",
        // transition
        "data-[state=open]:animate-dialogContentShow",
        focusRing,
        className,
      )}
      tremor-id="tremor-raw"
      {...props}
    />
  );

  return (
    <DialogPortal container={container}>
      {modal ? (
        <DialogOverlay className={isScoped ? "absolute" : undefined}>
          {content}
        </DialogOverlay>
      ) : (
        <div
          data-state="open"
          className={cx(
            dialogOverlayClassName,
            isScoped ? "absolute" : undefined,
          )}
        >
          {content}
        </div>
      )}
    </DialogPortal>
  );
});

DialogContent.displayName = "DialogContent";

const DialogHeader = ({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) => {
  return <div className={cx("flex flex-col gap-y-1", className)} {...props} />;
};

DialogHeader.displayName = "DialogHeader";

const DialogTitle = React.forwardRef<
  React.ElementRef<typeof DialogPrimitives.Title>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitives.Title>
>(({ className, ...props }, forwardedRef) => (
  <DialogPrimitives.Title
    ref={forwardedRef}
    className={cx(
      // base
      "text-lg font-semibold",
      // text color
      "text-ctext dark:text-dtext",
      className,
    )}
    {...props}
  />
));

DialogTitle.displayName = "DialogTitle";

const DialogDescription = React.forwardRef<
  React.ElementRef<typeof DialogPrimitives.Description>,
  React.ComponentPropsWithoutRef<typeof DialogPrimitives.Description>
>(({ className, ...props }, forwardedRef) => {
  return (
    <DialogPrimitives.Description
      ref={forwardedRef}
      className={cx("text-ctext2 dark:text-dtext2", className)}
      {...props}
    />
  );
});

DialogDescription.displayName = "DialogDescription";

const DialogFooter = ({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) => {
  return (
    <div
      className={cx(
        "flex flex-col-reverse gap-3 sm:flex-row sm:justify-end sm:gap-2",
        className,
      )}
      {...props}
    />
  );
};

DialogFooter.displayName = "DialogFooter";

export {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
};
