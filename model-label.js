export function modelLabel(id, model) {
    const alias = model?.alias?.trim();
    const name = model?.name.trim();
    if (alias && alias !== id)
        return alias;
    if (name && name !== id)
        return name;
    return '名称不可用';
}
