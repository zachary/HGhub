declare module "@tauri-apps/api/core" {
  export function invoke<T = unknown>(command: string, args?: Record<string, unknown>): Promise<T>;
  export function isTauri(): boolean;
  export function addPluginListener<T = unknown>(
    plugin: string,
    event: string,
    handler: (payload: T) => void,
  ): Promise<{ unregister: () => Promise<void> }>;
  export function listen<T = unknown>(
    event: string,
    handler: (event: { payload: T }) => void,
  ): Promise<() => void>;
}

declare module "@tauri-apps/api/window" {
  export interface WindowHandle {
    label: string;
    minimize(): Promise<void>;
    toggleMaximize(): Promise<void>;
    maximize(): Promise<void>;
    unmaximize(): Promise<void>;
    close(): Promise<void>;
    startDragging(): Promise<void>;
    startResizeDragging(direction: string): Promise<void>;
    isMaximized(): Promise<boolean>;
    isFullscreen(): Promise<boolean>;
    isAlwaysOnTop(): Promise<boolean>;
    setAlwaysOnTop(value: boolean): Promise<void>;
    onResized(handler: () => void): Promise<() => void>;
  }
  export function getCurrentWindow(): WindowHandle;
}
