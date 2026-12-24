"use client";
import { ReactNode } from "react";
import { AlertCircle, AlertTriangle, CheckCircle2, Info } from "lucide-react";
import { Modal } from "@/components/Modal";

export type DialogVariant = "danger" | "warning" | "info" | "success";

const ICONS = { danger: AlertTriangle, warning: AlertCircle, success: CheckCircle2, info: Info };

interface ConfirmDialogProps {
  title: string;
  message?: string;
  variant?: DialogVariant;
  confirmText: string;
  /** Omit for a notice with a single button. */
  cancelText?: string;
  /** While true the request is in flight: both buttons are disabled and the dialog cannot be dismissed. */
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
  /** Extra fields shown between the message and the buttons, e.g. a review note. */
  children?: ReactNode;
}

/**
 * The only confirmation dialog of the app. For a plain yes/no question call `confirm()` from `useDialog`;
 * render this component directly only when the confirmation needs extra fields.
 */
export function ConfirmDialog({ title, message, variant = "info", confirmText, cancelText, busy = false, onConfirm, onCancel, children }: ConfirmDialogProps) {
  const Icon = ICONS[variant];
  const cancel = () => { if (!busy) onCancel(); };
  return <Modal labelledBy="confirmation-heading" onClose={cancel} dismissOnBackdrop={!children}>
    <section className="dispatch-panel confirm-dialog">
      <div className="confirm-dialog-head">
        <span className={`confirm-dialog-icon ${variant}`}><Icon size={22} aria-hidden="true" /></span>
        <div>
          <h2 id="confirmation-heading">{title}</h2>
          {message && <p>{message}</p>}
        </div>
      </div>
      {children}
      <div className="confirm-dialog-actions">
        {cancelText && <button type="button" className="dispatch-button" onClick={cancel} disabled={busy}>{cancelText}</button>}
        <button type="button" className={`dispatch-button ${variant === "danger" ? "danger-solid" : "primary"}`} onClick={onConfirm} disabled={busy}>{confirmText}</button>
      </div>
    </section>
  </Modal>;
}
