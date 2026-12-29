// Manual refresh resets the interval. Slow reads never overlap or delay
// the other section, and a hidden panel keeps no scheduled work.
export function refreshGroup(buttons: [HTMLButtonElement, ...HTMLButtonElement[]], interval: number, read: () => Promise<void>) {
  let visible = false;
  let timer: number | undefined;
  async function refresh() {
    if (!visible || buttons[0].disabled) return;
    clearTimeout(timer);
    for (const button of buttons) button.disabled = true;
    try {
      await read();
    } finally {
      for (const button of buttons) button.disabled = false;
      if (visible) timer = setTimeout(refresh, interval);
    }
  }
  for (const button of buttons) button.onclick = refresh;
  return (active: boolean) => {
    if (visible === active) return;
    visible = active;
    if (visible) void refresh();
    else clearTimeout(timer);
  };
}
