export default {
  id: 'agents',
  title: 'Agents',
  searchPlaceholder: 'Filter agents by name, lane, repo, branch, host, or summary…',
  mount(ctx) {
    const { el, clearAndAppend } = ctx.ui;
    clearAndAppend(ctx.root, [
      el('section', { class: 'panel view-stub', 'data-view': 'agents' },
        el('div', { class: 'panel-head' },
          el('h2', { class: 'panel-title' }, 'Agents'),
          el('span', { class: 'badge' }, 'Preview'),
        ),
        el('p', { class: 'muted' }, 'Live Fleet and Completed Checkpoints view module (implemented in D4 #469).'),
      ),
    ]);
  },
  async refresh() {},
  unmount() {},
};
