import { providerID } from '../compat/opencode.js';
import { object } from '../gateway.js';
const text = (value) => typeof value === 'string' ? value.trim() : '';
// Agent transforms are shared by all sessions in a location. Apply the resolved
// binding to the new session's model override before either host selects it.
export function delegation(ctx) {
    const active = new Map();
    function context(sessionID, model) {
        // A request can use an agent or fallback model without a saved session.model.
        active.set(sessionID, model);
        if (model.providerID !== providerID)
            return;
        return 'When creating subagents or sessions (including leads and nested work), stay on Turngate. '
            + 'Omit the model to use the mapped agent setting or inherit this session. '
            + 'When specifying an approved model, use turngate/<modelID> with the requested speed and variant. '
            + 'Use #variant in OpenCode and a separate variant field in OpenChamber. Keep all approval requirements.';
    }
    async function binding(agentID) {
        if (!agentID)
            return;
        const { data: { model } } = await ctx.agent.get({ agentID });
        if (!model)
            return;
        const target = (await ctx.model.list()).data.find(m => m.providerID === providerID && m.id === model.id
            && m.enabled !== false && (!m.type || m.type === 'chat'));
        if (!target)
            return;
        return { id: target.id, variant: target.variants.find(v => v.id === model.variant)?.id };
    }
    async function callingModel({ sessionID, messageID }) {
        const model = active.get(sessionID) ?? (await ctx.session.get({ sessionID })).model;
        if (model)
            return model;
        // Reloading mid-stream loses the resolved model of an implicit selection.
        // Only consult history in this case, and only use the calling message.
        const messages = await ctx.session.context({ sessionID });
        return messages.findLast(m => m.id === messageID && m.type === 'assistant')?.model;
    }
    async function before(event) {
        const subagent = event.tool === 'subagent';
        const chamber = event.tool === 'openchamber';
        if (!subagent && !chamber && event.tool !== 'opencode_session_create')
            return;
        const input = object(event.input);
        if (!input || (chamber && input.action !== 'session.create'))
            return;
        const parent = await callingModel(event);
        if (parent?.providerID !== providerID)
            return;
        // OpenChamber also accepts flat arguments. Nested fields win on conflict.
        const parameters = chamber ? object(input.parameters) : undefined;
        const args = parameters ? { ...input, ...parameters } : input;
        const explicit = text(args.model);
        const agent = text(args.agent);
        let id, variant;
        if (explicit) {
            // Leave validation of explicit selections to the destination, including
            // unavailable models. Never silently substitute a different paid model.
            const ref = explicit.slice(explicit.indexOf('/') + 1);
            const hash = ref.indexOf('#');
            id = hash < 0 ? ref : ref.slice(0, hash);
            // OpenChamber treats "provider/" as no selection and can pick a native default.
            if (!id.trim())
                throw Error('Missing Turngate model ID. Use turngate/<modelID>.');
            variant = hash < 0 ? undefined : ref.slice(hash + 1);
        }
        else {
            const sessionID = subagent && text(args.sessionID);
            if (sessionID && (await ctx.session.get({ sessionID })).agent === agent)
                return;
            const configured = await binding(agent).catch(() => undefined);
            id = configured?.id ?? parent.id;
            variant = configured ? configured.variant : subagent && parent.variant === 'persistent' ? undefined : parent.variant;
        }
        const model = `${providerID}/${id}`;
        if (chamber) {
            variant = text(args.variant) || variant;
            const selection = { model, ...(variant && { variant }) };
            event.input = parameters ? { ...input, parameters: { ...parameters, ...selection } } : { ...input, ...selection };
        }
        else {
            event.input = { ...input, model: variant ? `${model}#${variant}` : model };
        }
    }
    return { context, before, forget: (sessionID) => active.delete(sessionID) };
}
