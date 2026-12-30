import { Events } from "@wailsio/runtime";
import { invoke } from "./core";

type UnlistenFn = () => void;

/**
 * Tauri window API compatible surface routed through the Go host service so
 * the window shell (frameless, state persistence, always-on-top) stays native.
 */
export function getCurrentWindow() {
  const call = <T = void>(command: string, args?: Record<string, unknown>) =>
    invoke<T>(command, args);
  return {
    label: "main",
    minimize: () => call("plugin:window|minimize"),
    toggleMaximize: () => call("plugin:window|toggle_maximize"),
    maximize: () => call("plugin:window|maximize"),
    unmaximize: () => call("plugin:window|unmaximize"),
    close: () => call("plugin:window|close"),
    startDragging: () => call("plugin:window|start_dragging"),
    startResizeDragging: (direction: string) =>
      call("plugin:window|start_resize", { direction }),
    isMaximized: () => call<boolean>("plugin:window|is_maximized"),
    isFullscreen: () => call<boolean>("plugin:window|is_fullscreen"),
    isAlwaysOnTop: () => call<boolean>("plugin:window|is_always_on_top"),
    setAlwaysOnTop: (value: boolean) => call("plugin:window|set_always_on_top", { value }),
    onResized: (handler: () => void): Promise<UnlistenFn> => {
      const off = Events.On("hghub:window-resized", () => handler());
      return Promise.resolve(() => { off(); });
    },
    onCloseRequested: (_handler: () => void): Promise<UnlistenFn> =>
      Promise.resolve(() => {}),
  };
}
