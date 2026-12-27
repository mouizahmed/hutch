import type { ReactNode } from "react";
import { Dialog, Modal, ModalOverlay } from "react-aria-components";
import { useOpenModal } from "../lib/hooks";

/** The width terminals and logs open at, so one can take the other's place. */
export const TERMINAL_WIDTH = "w-[min(1140px,84vw)]";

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
      <Modal className={`h-full border-line bg-bg text-ink outline-none max-md:w-full! max-md:border-x-0! ${side === "right" ? "border-l" : "border-r"} ${className}`}>
        <Dialog aria-label={label} className="flex h-full flex-col outline-none">
          {children}
        </Dialog>
      </Modal>
    </ModalOverlay>
  );
}
