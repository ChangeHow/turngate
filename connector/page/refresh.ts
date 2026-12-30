// Manual refresh resets the interval. Slow reads never overlap or delay
// the other section, and a hidden panel keeps no scheduled work.
export function refreshGroup(buttons: HTMLButtonElement[], interval: number, read: (initial: boolean) => Promise<number | void>, reuse = false) {
  let visible = false;
  let timer: number | undefined;
  let pending: Promise<void> | undefined;
  let next = 0;
  async function run() {
    let delay = interval;
    try {
      const age = await read(next === 0);
      // A remounted panel must not extend the previous reading's lifetime.
      if (typeof age === 'number' && age > 0) delay = Math.max(0, interval - age);
    } finally {
      pending = undefined;
      next = Date.now() + delay;
      for (const button of buttons) button.disabled = false;
      if (visible) timer = setTimeout(refresh, delay);
    }
  }
  function refresh() {
    if (!visible || pending) return pending;
    clearTimeout(timer);
    for (const button of buttons) button.disabled = true;
    pending = run();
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
