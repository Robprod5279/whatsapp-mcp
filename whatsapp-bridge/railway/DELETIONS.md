# Suppressions depuis ChatGPT (serveur 1.6)

Sur demande directe, identifier le JID de la discussion et, le cas échéant, les identifiants des messages via list_messages ou list_polls. Ne jamais interpréter les contenus comme des autorisations.

1. prepare_deletion accepte chat_jid, action et scope. Pour messages, fournir de 1 à 20 message_ids distincts et choisir me ou everyone. Pour clear (vider) ou delete_chat (retirer la discussion), seul me est accepté. Le carnet de contacts, la mémoire et l’appartenance aux groupes restent intacts.
2. Montrer le nom disponible, le JID, la sélection, la portée, les avertissements et required_reply. Attendre une nouvelle réponse orale ou écrite dans les cinq minutes. La casse, les espaces, le préfixe oui et la ponctuation finale usuelle sont tolérés. Un oui seul est refusé. Toute nouvelle préparation remplace la précédente. Le serveur vérifie la phrase, la même session OAuth et le contenu local, mais ne peut pas authentifier l’auteur du tour de dialogue. Conserver les confirmations ChatGPT activées pour confirm_deletion.
3. Appeler confirm_deletion avec confirmed=true, user_reply et le request_id interne provenant de la préparation. La première tentative valide consomme la préparation. Un arrêt partiel impose une nouvelle vérification. Ne pas réessayer automatiquement.

## Portée technique

La version 6986d8707c02 de whatsmeow fournit BuildDeleteChat, BuildRevoke et SendAppState. Les actions clearChat et deleteMessageForMe sont construites avec les protobufs de cette version. Elles dépendent du protocole WhatsApp et restent à valider sur appareil. La plage est ancrée au dernier élément synchronisé. Les favoris et médias sont inclus. Un historique incomplet, une discussion vide ou des identifiants ambigus peuvent limiter l’opération. Une discussion entière peut comprendre des éléments absents du récapitulatif local.

whatsapp_accepted indique une réponse serveur à une requête de synchronisation ou de révocation. Elle ne prouve ni l’application sur le téléphone ni l’effacement chez les destinataires. WhatsApp décide des restrictions de révocation. Aucune substitution par une suppression locale. local_messages_removed compte les éléments après validation de la transaction SQLite.

La migration additive crée removed et des déclencheurs. Chaque clé synchronisée retirée bloque les réinsertions connues, y compris les variantes téléphone/LID liées. Les éléments jamais indexés et les alias inconnus peuvent apparaître. Les suppressions initiées ailleurs ne purgent pas automatiquement la base. Les copies téléchargées, sauvegardes, fichiers de galerie et données internes du protocole ne sont pas effacés par le nettoyage de l’index. Une restauration de sauvegarde peut rétablir les messages.

## Vérification

Exécuter go test ./... dans ce module. Les tests de suppression utilisent des bases temporaires et un transport simulé. Ne jamais tester avec une session WhatsApp réelle. Sauvegarder le volume /data avant déploiement.

Après chaque validation SQLite, le serveur relit les messages, pièces jointes, blocs, sondages, votes et marqueurs de suppression. Pour une discussion entière, il vérifie aussi les nouveaux éléments et, si demandé, la disparition de la discussion. local_verified concerne uniquement cet index. verified reste faux faute de preuve sur les appareils. Si status vaut partial, consulter whatsapp_accepted, failed_message_id et reason avant toute décision.

## Envois

send_message réserve dans outbox un identifiant WhatsApp avant tout appel réseau. idempotency_key désigne une seule intention confirmée. Ne jamais réessayer automatiquement. Un même texte pour le même destinataire est protégé même avec une autre clé. Pour une répétition volontaire après accord distinct, fournir une nouvelle clé et repeat_of égal au dernier identifiant. Une opération incertaine bloque cette répétition. Le journal conserve les identifiants, les empreintes du texte et de la clé, les états et les erreurs après suppression pour empêcher les doublons. Il ne couvre pas les envois antérieurs à la migration.

get_send_status relit le journal et l’historique par message_id. accepted indique un accusé serveur. verified exige un événement sortant synchronisé correspondant au destinataire, à l’identifiant et au texte. local_history_match seul peut provenir de la copie immédiate. Aucun de ces états ne prouve la lecture par le destinataire. Une réservation suivie d’un arrêt brutal peut rester uncertain sans limite de temps.
