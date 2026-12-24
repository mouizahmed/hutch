import type { ReactNode } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import { useOpenModal } from "../lib/hooks";

/** The width terminals and logs open at, so one can take the other's place. */
export const TERMINAL_WIDTH = "w-full md:w-[min(1140px,84vw)]";

/**
 * A panel over the edge of the page: a modal dialog like ModalFrame, full height.
 * Focus stays in it and goes back where it was; Escape and a click outside close it.
 */
export function SidePanel({
  label,
  side = "right",
  ownKeys = false,
  className,
  onClose,
  children,
}: {
  label: string;
  side?: "left" | "right";
  /** It handles Escape itself: a terminal's belongs to the program in it. */
  ownKeys?: boolean;
  /** Its width, and anything else its own. */
  className: string;
  onClose: () => void;
  children: ReactNode;
}) {
  useOpenModal(onClose, !ownKeys);
  return (
    <ModalOverlay
      isOpen
      isDismissable
      isKeyboardDismissDisabled
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      className={`fixed inset-0 z-50 flex bg-[var(--scrim)] ${side === "right" ? "justify-end" : ""}`}
    >
      <Modal className={`h-full border-line bg-bg text-ink outline-none ${side === "right" ? "border-l" : "border-r"} ${className}`}>
        <Dialog aria-label={label} className="flex h-full flex-col outline-none">
          {children}
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}
