// Manual refresh resets the interval. Slow reads never overlap or delay
// the other section, and a hidden panel keeps no scheduled work.
export function refreshGroup(buttons: HTMLButtonElement[], interval: number, read: () => Promise<void>, reuse = false) {
  let visible = false;
  let timer: number | undefined;
  let pending: Promise<void> | undefined;
  let next = 0;
  function refresh() {
    if (!visible || pending) return pending;
    clearTimeout(timer);
    for (const button of buttons) button.disabled = true;
    pending = read().finally(() => {
      pending = undefined;
      next = Date.now() + interval;
      for (const button of buttons) button.disabled = false;
      if (visible) timer = setTimeout(refresh, interval);
    });
    return pending;
  }
  for (const button of buttons) button.onclick = refresh;
  return Object.assign((active: boolean) => {
    if (visible === active) return;
    visible = active;
    if (visible && reuse && next > Date.now()) timer = setTimeout(refresh, next - Date.now());
    else if (visible) void refresh();
    else clearTimeout(timer);
  }, { refresh });
}
