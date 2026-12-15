export default {
  id: 'messages',
  title: 'Messages',
  searchPlaceholder: 'Filter messages by sender, recipient, subject, or body…',
  mount(ctx) {
    const { el, clearAndAppend } = ctx.ui;
    clearAndAppend(ctx.root, [
      el('section', { class: 'panel view-stub', 'data-view': 'messages' },
        el('div', { class: 'panel-head' },
          el('h2', { class: 'panel-title' }, 'Messages'),
          el('span', { class: 'badge' }, 'Preview'),
        ),
        el('p', { class: 'muted' }, 'Agent Messages, Composer, and Live Push view module (implemented in D6 #471).'),
      ),
    ]);
  },
  async refresh() {},
  unmount() {},
};
