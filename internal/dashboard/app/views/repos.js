export default {
  id: 'repos',
  title: 'Repos',
  searchPlaceholder: 'Filter mounted repositories, local corpora, or auto reviews…',
  mount(ctx) {
    const { el, clearAndAppend } = ctx.ui;
    clearAndAppend(ctx.root, [
      el('section', { class: 'panel view-stub', 'data-view': 'repos' },
        el('div', { class: 'panel-head' },
          el('h2', { class: 'panel-title' }, 'Repos & Auto Reviews'),
          el('span', { class: 'badge' }, 'Preview'),
        ),
        el('p', { class: 'muted' }, 'Mounted Repositories, Local Corpora, and Auto Reviews view module (implemented in D8 #473).'),
      ),
    ]);
  },
  async refresh() {},
  unmount() {},
};
