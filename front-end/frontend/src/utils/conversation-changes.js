// Reaplica eventos que chegaram enquanto a lista inicial era carregada.
// Uma resposta antiga do Go não pode apagar uma conversa ou presença mais recente.
export function applyConversationChange(conversations, change) {
  if (change.type === 'updated') {
    return [...conversations.filter((conversation) => conversation.id !== change.conversation.id), change.conversation];
  }
  if (change.type === 'removed') {
    return conversations.filter((conversation) => conversation.id !== change.id);
  }
  if (change.type === 'presence') {
    return conversations.map((conversation) =>
      conversation.members?.some((member) => member.user_id === change.userId && member.online !== change.online)
        ? {
            ...conversation,
            members: conversation.members.map((member) =>
              member.user_id === change.userId ? { ...member, online: change.online } : member,
            ),
          }
        : conversation,
    );
  }
  return conversations;
}
