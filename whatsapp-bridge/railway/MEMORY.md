# Mémoire WhatsApp Personnel

Le serveur mono-utilisateur chiffre la mémoire avec AES-256-GCM. La table owner_memory se trouve dans /data/inbox.db, sur le volume existant. Ce chiffrement concerne les préférences et les contacts mémorisés. Les tables de messages et la session whatsmeow restent séparées et inchangées.

Conserver MEMORY_KEY (32 octets aléatoires encodés en base64) dans le gestionnaire de secrets et sauvegarder le volume avec des droits restreints. Une nouvelle clé ne déchiffrera pas la mémoire existante. Ne jamais régénérer cette clé lors d’un redéploiement. L’application refuse une clé invalide. MEMORY_BOOTSTRAP est facultatif. Il contient un seul contact JSON chiffré avec la même clé, un nonce aléatoire de 12 octets préfixé et les données associées seed-v1, en base64. Vider cette variable une fois le premier démarrage validé. La suppression de la mémoire conserve la ligne chiffrée vide pour empêcher un réimport.

Les outils utilisent la même autorisation OAuth WhatsApp. search_memory accepte id, search, target et offset. save_memory attend kind, text et éventuellement target ou phone et aliases. update_memory remplace la valeur entière par id. delete_memory vise un seul id. clear_memory exige delete_all vrai. Ces suppressions logiques ne purgent pas les sauvegardes historiques, le carnet WhatsApp ou les messages.

Un surnom exact enregistré permet d’envoyer au numéro associé, même sans conversation synchronisée. Les autres envois exigent un JID synchronisé. Les préférences sont transmises comme contexte, sans modifier le texte d’un envoi. Le serveur ignore les messages comme source de préférences. Seul le client peut déterminer si la consigne vient directement de l’utilisateur. Après modification des outils, actualiser la liste des actions du connecteur dans ChatGPT si nécessaire.

Tests locaux avec Go 1.27 et CGO disponible, depuis ce répertoire avec go test -race ./... et go vet ./...

## Recherche et confirmation (1.2)

Chaque lecture utilise le carnet local actuel et les associations numéro/LID du terminal. list_chats accepte search et classe les correspondances avant pagination. no_history indique un contact sans texte synchronisé. list_messages accepte un nom ou identifiant dans chat_jid et une expression dans search. En cas de candidates, faire choisir la discussion puis utiliser son identifiant exact. Les deux outils renvoient total avant limit et offset. Le périmètre couvre les textes effectivement archivés, hors messages éphémères et à vue unique.

Avant chaque envoi, présenter le texte et le destinataire puis attendre la confirmation de l’utilisateur. Le serveur exige confirmed=true et ne résout jamais les correspondances approximatives pour envoyer. Le client est responsable de recueillir cette confirmation.
