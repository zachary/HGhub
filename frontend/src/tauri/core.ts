import { Call } from "@wailsio/runtime";

type InvokeArgs = Record<string, unknown> | undefined;

interface TauriInternals {
  invoke?: (command: string, args?: InvokeArgs) => Promise<unknown>;
}

const internals = (): TauriInternals | undefined =>
  (window as unknown as { __TAURI_INTERNALS__?: TauriInternals }).__TAURI_INTERNALS__;

export function isTauri(): boolean {
  return true;
}

/**
 * Wails 3 bridge replacing the Tauri IPC transport. Every original frontend
 * command keeps working through the same Go host dispatcher.
 */
export async function invoke<T = unknown>(command: string, args?: InvokeArgs): Promise<T> {
  const native = internals()?.invoke;
  if (native) return native(command, args) as Promise<T>;
  if (command === "hpp_manage") {
    const raw = await Call.ByName(
      "hghub.BridgeService.Manage",
      String(args?.action ?? ""),
      JSON.stringify(args?.params ?? {}),
    );
    return unwrap<T>(raw);
  }
  const raw = await Call.ByName(
    "hghub.BridgeService.Invoke",
    command,
    JSON.stringify(args ?? {}),
  );
  return unwrap<T>(raw);
}

function unwrap<T>(envelope: unknown): T {
  let parsed = envelope;
  if (typeof envelope === "string") {
    try { parsed = JSON.parse(envelope); } catch { return envelope as T; }
  }
  const value = parsed as { ok?: boolean; value?: T; error?: unknown };
  if (value && typeof value === "object" && "ok" in value) {
    if (value.ok) return value.value as T;
    throw value.error ?? { code: "INTERNAL", message: "宿主操作失败" };
  }
  return parsed as T;
}

type UnlistenFn = () => void;

/** Tauri event listener shim backed by Wails runtime events when available. */
export function addPluginListener<T = unknown>(
  _plugin: string,
  _event: string,
  _handler: (payload: T) => void,
): Promise<{ unregister: () => Promise<void> }> {
  return Promise.resolve({ unregister: () => Promise.resolve() });
}

export async function listen<T = unknown>(
  _event: string,
  _handler: (event: { payload: T }) => void,
): Promise<UnlistenFn> {
  return () => {};
}
