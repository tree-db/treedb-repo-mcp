export default {
  id: 'knowledge',
  title: 'Knowledge',
  searchPlaceholder: 'Search memories, architecture invariants, or unified activity log…',
  mount(ctx) {
    const { el, clearAndAppend } = ctx.ui;
    clearAndAppend(ctx.root, [
      el('section', { class: 'panel view-stub', 'data-view': 'knowledge' },
        el('div', { class: 'panel-head' },
          el('h2', { class: 'panel-title' }, 'Knowledge & Activity'),
          el('span', { class: 'badge' }, 'Preview'),
        ),
        el('p', { class: 'muted' }, 'Knowledge Base, Drift Explorer, and Unified Activity Log view module (implemented in D7 #472).'),
      ),
    ]);
  },
  async refresh() {},
  unmount() {},
};
