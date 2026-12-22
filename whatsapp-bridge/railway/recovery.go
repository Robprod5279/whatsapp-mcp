package main

import (
 "context"
 "database/sql"
 "errors"
 "log"
 "os"
 "strings"
 "time"

 "go.mau.fi/whatsmeow/types"
)

// Keep one durable cursor per chat. Never infer delivery from a successful request.
func (a *app) planRecovery()error{
 tx,err:=a.db.Begin()
 if err!=nil{return err}
 defer tx.Rollback()
 // A new connection can cause repeated offline batches. Limit automatic
 // recovery to a few recently active chats, at most once per six hours.
 res,err:=tx.Exec(`INSERT INTO sync_state VALUES('planned','',unixepoch(),1)
 ON CONFLICT(kind,chat) DO UPDATE SET ts=unixepoch(),n=n+1 WHERE ts<unixepoch()-21600`)
 if err!=nil{return err}
 n,err:=res.RowsAffected()
 if err!=nil{return err}
 if n>0 {
  _,err=tx.Exec(`INSERT INTO sync_jobs
  SELECT jid,(SELECT id FROM messages WHERE chat_jid=jid ORDER BY timestamp DESC,id DESC LIMIT 1),0,unixepoch(),'queued'
  FROM chats WHERE EXISTS(SELECT 1 FROM messages WHERE chat_jid=jid)
  ORDER BY last_message_time DESC,jid LIMIT 8
  ON CONFLICT(chat) DO UPDATE SET anchor=excluded.anchor,attempt=0,due=unixepoch(),state='queued'
  WHERE sync_jobs.anchor<>excluded.anchor AND sync_jobs.state IN ('received','failed')`)
  if err!=nil{return err}
 }
 // Upgrade only open jobs from the original scheduler once, without
 // touching successful windows or increasing the three-attempt budget.
 res,err=tx.Exec("INSERT OR IGNORE INTO sync_state VALUES('alias_retry_v1','',unixepoch(),1)")
 if err!=nil{return err}
 n,err=res.RowsAffected()
 if err!=nil{return err}
 if n>0 {
  if _,err=tx.Exec("UPDATE sync_jobs SET due=min(due,unixepoch()+10) WHERE state='waiting' AND attempt<3");err!=nil{return err}
 }
 // Administrative replay: unique run label and up to 25 exact JIDs.
 run:=os.Getenv("SYNC_RUN")
 if run!="" {
  if len(run)>80{return errors.New("invalid run")}
  res,err=tx.Exec("INSERT OR IGNORE INTO sync_state VALUES(?, '',unixepoch(),1)","manual_"+run)
  if err!=nil{return err}
  n,err=res.RowsAffected()
  if err!=nil{return err}
  if n>0 {
   list:=strings.Split(os.Getenv("SYNC_CHATS"),",")
   if len(list)>25{return errors.New("too many chats")}
   for _,chat:=range list{
    chat=strings.TrimSpace(chat)
    if !validChat.MatchString(chat){return errors.New("invalid chat")}
    pn,lid:=a.pairIDs(context.Background(),chat)
    res,err=tx.Exec(`INSERT INTO sync_jobs SELECT chat_jid,id,0,unixepoch()-1,'queued' FROM messages WHERE chat_jid IN (?,?) ORDER BY timestamp DESC,id DESC LIMIT 1
    ON CONFLICT(chat) DO UPDATE SET anchor=excluded.anchor,attempt=0,due=excluded.due,state='queued'`,pn,lid)
    if err!=nil{return err}
    if size,err:=res.RowsAffected();err!=nil || size==0{return errors.New("no anchor")}
   }
  }
 }
 return tx.Commit()
}
func (a *app) historyArrived(chat string){
 pn,lid:=a.pairIDs(context.Background(),chat)
 res,err:=a.db.Exec("UPDATE sync_jobs SET state='received' WHERE chat IN (?,?) AND state='waiting'",pn,lid)
 if err!=nil{a.issue(chat,"ack");return}
 if n,e:=res.RowsAffected();e!=nil{a.issue(chat,"ack")}else if n>0{log.Print("sync history window observed")}
}

func (a *app) recoverOne(request func(types.MessageInfo)error)error{
 var chat,state string
 var attempt int
 var i types.MessageInfo
 err:=a.db.QueryRow("SELECT chat,anchor,attempt,state FROM sync_jobs WHERE state IN ('queued','waiting') AND due<=unixepoch() ORDER BY due,chat LIMIT 1").Scan(&chat,&i.ID,&attempt,&state)
 if err==sql.ErrNoRows{return nil}
 if err!=nil{return err}
 if state=="waiting"{a.issue(chat,"window_unconfirmed")}
 var ts int64
 i.Chat,err=types.ParseJID(chat)
 if err!=nil{return err}
 err=a.db.QueryRow("SELECT timestamp,is_from_me FROM messages WHERE chat_jid=? AND id=?",chat,i.ID).Scan(&ts,&i.IsFromMe)
 if err!=nil && err!=sql.ErrNoRows{return err}
 if attempt>=3 || err==sql.ErrNoRows{
  a.issue(chat,"window_failed")
  _,err=a.db.Exec("UPDATE sync_jobs SET state='failed' WHERE chat=? AND state=? AND anchor=?",chat,state,i.ID)
  return err
 }
 i.Timestamp=time.Unix(ts,0)
 res,err:=a.db.Exec("UPDATE sync_jobs SET state='waiting',attempt=attempt+1,due=unixepoch()+? WHERE chat=? AND state=? AND anchor=?",120<<attempt,chat,state,i.ID)
 if err!=nil{return err}
 if n,e:=res.RowsAffected();e!=nil || n==0{return e}
 // Use the verified other address on a retry. The anchor and
 // tombstone checks remain tied to the stored chat.
 if attempt>0 {
  pn,lid:=a.pairIDs(context.Background(),chat)
  if lid!="" && pn!=lid {
   alternate:=lid
   if chat==lid {alternate=pn}
   j,parseErr:=types.ParseJID(alternate)
   if parseErr!=nil{return parseErr}
   i.Chat=j
   log.Print("sync retry with verified alias")
  }
 }
 if err=request(i);err!=nil{a.issue(chat,"request")}else{log.Print("sync window requested")}
 return nil
}

func (a *app) recoveryLoop(){
 tick:=time.NewTicker(5*time.Second)
 defer tick.Stop()
 for range tick.C {
  if !a.client.IsLoggedIn(){continue}
  if err:=a.recoverOne(func(i types.MessageInfo)error{
   ctx,cancel:=context.WithTimeout(context.Background(),30*time.Second)
   defer cancel()
   _,err:=a.client.SendPeerMessage(ctx,a.client.BuildHistorySyncRequest(&i,50))
   return err
  });err!=nil{a.issue("","recovery")}
 }
}
