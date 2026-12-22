package main

import (
 "context"
 "database/sql"
 "errors"
 "log"
 "time"

 wa "go.mau.fi/whatsmeow/proto/waE2E"
 "go.mau.fi/whatsmeow/types/events"
)

func (a *app) record(m *events.Message,name string) {
 if m==nil {a.issue("","empty_event");return}
 if m.Message==nil {
  chat:=m.Info.Chat.ToNonAD().String()
  if m.SourceWebMsg!=nil && m.SourceWebMsg.GetMessageStubType()!=0 {
   a.observe("unindexed_event",chat)
   log.Print("sync history stub without content")
  } else {a.issue(chat,"empty_event")}
  return
 }
 i:=m.Info
 chat:=i.Chat.ToNonAD().String()
 if m.IsViewOnce || m.IsViewOnceV2 || m.IsViewOnceV2Extension || m.IsEphemeral || m.SourceWebMsg.GetEphemeralDuration()!=0 || m.SourceWebMsg.GetEphemeralExpirationTimestamp()!=0 {return}
 if !validChat.MatchString(chat) { a.observe("outside_scope","");return }
 msg:=m.Message
 // ParseWebMessage may already have replaced the protocol envelope with its payload.
 p:=msg.GetProtocolMessage()
 if m.RawMessage!=nil {
  raw:=(&events.Message{RawMessage:m.RawMessage}).UnwrapRaw()
  if raw.Message.GetProtocolMessage().GetType()==wa.ProtocolMessage_MESSAGE_EDIT {p=raw.Message.GetProtocolMessage()}
 }
 var edit int64
 if p.GetType()==wa.ProtocolMessage_MESSAGE_EDIT {
  i.ID=p.GetKey().GetID()
  inner:=(&events.Message{RawMessage:p.GetEditedMessage()}).UnwrapRaw()
  if inner.IsViewOnce || inner.IsEphemeral {return}
  msg=inner.Message
  edit=p.GetTimestampMS()
  if edit<=0 {edit=i.Timestamp.UnixMilli()}
  if i.ID=="" || msg==nil || edit<=0 {a.issue(chat,"invalid_edit");return}
 } else if m.IsEdit {edit=i.Timestamp.UnixMilli()}
 if name=="" && !i.IsGroup && !i.IsFromMe {name=i.PushName}
 if pollBody(msg)!=nil || msg.GetPollUpdateMessage()!=nil {
  if err:=a.recordPoll(m,name);err!=nil {a.issue(chat,"poll")} else {a.observe("poll_event",chat)}
  return
 }
 if msg.GetExtendedTextMessage().GetContextInfo().GetExpiration()>0 {return}
 body:=msg.GetConversation()
 if body=="" {body=msg.GetExtendedTextMessage().GetText()}
 media:=detect(msg)
 if media!=nil {
  if media.private{return}
  body=media.caption
 }
 if body=="" && media==nil {a.observe("unindexed_event",chat);return}
 if i.IsFromMe && body!="" && media==nil && edit==0 {a.observeSend(chat,i.ID,body)}
 a.persistMessage(chat,name,i.ID,i.Sender.ToNonAD().String(),body,i.Timestamp.Unix(),i.IsFromMe,media,edit)
}

func (a *app) storeMessage(chat,name,id,sender,body string,ts int64,mine bool,media *attachment){
 a.persistMessage(chat,name,id,sender,body,ts,mine,media,0)
}

func (a *app) persistMessage(chat,name,id,sender,body string,ts int64,mine bool,media *attachment,edit int64){
 if (body=="" && media==nil)|| id=="" || !validChat.MatchString(chat) {a.issue("","invalid_message");return}
 pn,lid:=a.pairIDs(context.Background(),chat)
 for attempt:=0;attempt<3;attempt++ {
  err:=func() error{
   tx,err:=a.db.Begin()
   if err!=nil{return err}
   defer tx.Rollback()
   var removed bool
   if err=tx.QueryRow("SELECT EXISTS(SELECT 1 FROM removed WHERE chat IN (?,?,?) AND id=?)",chat,pn,lid,id).Scan(&removed);err!=nil{return err}
   if removed{return nil}
   // Enrich the original row on replay through a verified alias.
   if lid!="" {
    var existing string
    lookup:=tx.QueryRow("SELECT chat_jid FROM messages WHERE chat_jid IN (?,?) AND id=? ORDER BY (chat_jid=?) DESC LIMIT 1",pn,lid,id,chat).Scan(&existing)
    if lookup==nil {chat=existing} else if lookup!=sql.ErrNoRows{return lookup}
   }
   var prev,author string
   var prior int64
   var outgoing bool
   err=tx.QueryRow("SELECT content,sender,is_from_me,coalesce(e.ms,0) FROM messages m LEFT JOIN sync_edits e ON e.chat=m.chat_jid AND e.mid=m.id WHERE m.chat_jid=? AND m.id=?",chat,id).Scan(&prev,&author,&outgoing,&prior)
   exists:=err==nil
   if err!=nil && !errors.Is(err,sql.ErrNoRows){return err}
   if exists && (mine!=outgoing || (!mine && iGroup(chat) && sender!=author && !a.sameSender(sender,author))) {return errors.New("identity conflict")}
   _,err=tx.Exec("INSERT INTO chats VALUES(?,?,?) ON CONFLICT(jid) DO UPDATE SET last_message_time=max(last_message_time,excluded.last_message_time),name=coalesce(nullif(excluded.name,''),name)",chat,name,ts)
   if err!=nil{return err}
   if !exists {
    _,err=tx.Exec("INSERT INTO messages VALUES(?,?,?,?,?,?)",chat,id,sender,body,ts,mine)
   } else if edit>prior || (prior==0 && prev=="" && body!="") {
    if prev!=body {
     if _,err=tx.Exec("INSERT OR IGNORE INTO sync_versions VALUES(?,?,?,?)",chat,id,prior,prev);err!=nil{return err}
    }
    _,err=tx.Exec("UPDATE messages SET content=? WHERE chat_jid=? AND id=?",body,chat,id)
   } else if prior>0 && edit==0 {
    _,err=tx.Exec("UPDATE messages SET timestamp=min(timestamp,?) WHERE chat_jid=? AND id=?",ts,chat,id)
   }
   if err!=nil{return err}
   if edit>prior {
    if _,err=tx.Exec("INSERT INTO sync_edits VALUES(?,?,?) ON CONFLICT(chat,mid) DO UPDATE SET ms=excluded.ms",chat,id,edit);err!=nil{return err}
   }
   if media!=nil {if err=a.storeAttachment(tx,chat,id,media);err!=nil{return err}}
   if _,err=tx.Exec("INSERT INTO sync_state VALUES('indexed',?,unixepoch(),1) ON CONFLICT(kind,chat) DO UPDATE SET ts=unixepoch(),n=n+1",chat);err!=nil{return err}
   return tx.Commit()
  }()
  if err==nil{return}
  a.issue(chat,"write")
  if attempt<2 {time.Sleep(time.Duration(attempt+1)*150*time.Millisecond)}
 }
}

func iGroup(chat string)bool{return len(chat)>=5 && chat[len(chat)-5:]=="@g.us"}
func (a *app) sameSender(x,y string)bool{
 p,l:=a.pairIDs(context.Background(),x)
 return y!="" && (p==y || l==y)
}
