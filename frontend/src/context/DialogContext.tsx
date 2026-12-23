"use client";

import { ConfirmDialog, type DialogVariant } from "@/components/ConfirmDialog";
import React, { createContext, useContext, useState, useCallback, useRef } from "react";
import { AlertTriangle, AlertCircle, CheckCircle2, Info } from "lucide-react";

export type { DialogVariant };

export interface ConfirmOptions {
  title?: string;
  message: string;
  confirmText?: string;
  cancelText?: string;
  variant?: DialogVariant;
}

export interface AlertOptions {
  title?: string;
  message: string;
  confirmText?: string;
  variant?: DialogVariant;
}

export interface ToastItem {
  id: string;
  message: string;
  variant: DialogVariant;
}

interface DialogContextType {
  confirm: (options: ConfirmOptions | string) => Promise<boolean>;
  alert: (options: AlertOptions | string) => Promise<void>;
  toast: (message: string, variant?: DialogVariant) => void;
}

const DialogContext = createContext<DialogContextType | undefined>(undefined);

export function DialogProvider({ children }: { children: React.ReactNode }) {
  // Confirm/Alert state
  const [dialogState, setDialogState] = useState<{
    isOpen: boolean;
    isConfirm: boolean;
    title: string;
    message: string;
    confirmText: string;
    cancelText: string;
    variant: DialogVariant;
  }>({
    isOpen: false,
    isConfirm: true,
    title: "",
    message: "",
    confirmText: "Xác nhận",
    cancelText: "Hủy",
    variant: "info",
  });

  const resolverRef = useRef<((value: boolean) => void) | null>(null);

  // Toast state
  const [toasts, setToasts] = useState<ToastItem[]>([]);

  const toast = useCallback((message: string, variant: DialogVariant = "info") => {
    const id = Math.random().toString(36).substring(2, 9);
    setToasts((prev) => [...prev, { id, message, variant }]);
    setTimeout(() => {
      setToasts((prev) => prev.filter((t) => t.id !== id));
    }, 4000);
  }, []);

  const confirm = useCallback((options: ConfirmOptions | string): Promise<boolean> => {
    const opts: ConfirmOptions = typeof options === "string" ? { message: options } : options;
    return new Promise<boolean>((resolve) => {
      resolverRef.current = resolve;
      setDialogState({
        isOpen: true,
        isConfirm: true,
        title: opts.title || (opts.variant === "danger" ? "Xác nhận hành động" : "Xác nhận"),
        message: opts.message,
        confirmText: opts.confirmText || (opts.variant === "danger" ? "Xác nhận xóa / hủy" : "Đồng ý"),
        cancelText: opts.cancelText || "Hủy bỏ",
        variant: opts.variant || "info",
      });
    });
  }, []);

  const alert = useCallback((options: AlertOptions | string): Promise<void> => {
    const opts: AlertOptions = typeof options === "string" ? { message: options } : options;
    return new Promise<void>((resolve) => {
      resolverRef.current = () => resolve();
      setDialogState({
        isOpen: true,
        isConfirm: false,
        title: opts.title || (opts.variant === "danger" ? "Đã xảy ra lỗi" : opts.variant === "success" ? "Thành công" : "Thông báo"),
        message: opts.message,
        confirmText: opts.confirmText || "Đã hiểu",
        cancelText: "",
        variant: opts.variant || (opts.title?.includes("lỗi") || opts.title?.includes("Lỗi") ? "danger" : "info"),
      });
    });
  }, []);

  const handleClose = (result: boolean) => {
    setDialogState((prev) => ({ ...prev, isOpen: false }));
    if (resolverRef.current) {
      resolverRef.current(result);
      resolverRef.current = null;
    }
  };

  return (
    <DialogContext.Provider value={{ confirm, alert, toast }}>
      {children}

      {dialogState.isOpen && (
        <ConfirmDialog
          title={dialogState.title}
          message={dialogState.message}
          variant={dialogState.variant}
          confirmText={dialogState.confirmText}
          cancelText={dialogState.isConfirm ? dialogState.cancelText : undefined}
          onConfirm={() => handleClose(true)}
          onCancel={() => handleClose(false)}
        />
      )}

      {/* Floating Toast Notifications */}
      {toasts.length > 0 && (
        <div className="fixed bottom-4 right-4 left-4 sm:left-auto z-[110] flex flex-col gap-2 pointer-events-none sm:max-w-sm">
          {toasts.map((t) => (
            <div
              key={t.id}
              role="status"
              className={`pointer-events-auto flex items-center gap-3 p-4 rounded-xl border backdrop-blur-lg shadow-2xl animate-in slide-in-from-bottom-5 duration-200 ${
                t.variant === "success"
                  ? "bg-emerald-50 dark:bg-emerald-950/90 border-emerald-200 dark:border-emerald-500/40 text-emerald-800 dark:text-emerald-200"
                  : t.variant === "danger"
                  ? "bg-red-50 dark:bg-red-950/90 border-red-200 dark:border-red-500/40 text-red-800 dark:text-red-200"
                  : t.variant === "warning"
                  ? "bg-amber-50 dark:bg-amber-950/90 border-amber-200 dark:border-amber-500/40 text-amber-800 dark:text-amber-200"
                  : "bg-white dark:bg-slate-900/90 border-blue-200 dark:border-blue-500/40 text-blue-900 dark:text-blue-200"
              }`}
            >
              {t.variant === "success" && <CheckCircle2 className="w-5 h-5 text-emerald-600 dark:text-emerald-400 shrink-0" />}
              {t.variant === "danger" && <AlertTriangle className="w-5 h-5 text-red-600 dark:text-red-400 shrink-0" />}
              {t.variant === "warning" && <AlertCircle className="w-5 h-5 text-amber-600 dark:text-amber-400 shrink-0" />}
              {t.variant === "info" && <Info className="w-5 h-5 text-blue-600 dark:text-blue-400 shrink-0" />}
              <span className="text-sm font-medium flex-1">{t.message}</span>
            </div>
          ))}
        </div>
      )}
    </DialogContext.Provider>
  );
}

export function useDialog() {
  const context = useContext(DialogContext);
  if (!context) {
    throw new Error("useDialog must be used within a DialogProvider");
  }
  return context;
}
