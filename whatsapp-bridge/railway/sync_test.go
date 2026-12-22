package main
import (
 "errors"
 "testing"
 "time"
 wa "go.mau.fi/whatsmeow/proto/waE2E"
 "go.mau.fi/whatsmeow/types"
 "go.mau.fi/whatsmeow/types/events"
)

func TestEditedCaptionReplay(t *testing.T){
 a:=fakeApp(t)
 m:=fakePoll("original",1)
 m.Message=&wa.Message{ImageMessage:&wa.ImageMessage{Caption:new("avant"),FileLength:new(uint64(82000))}}
 a.record(m,"")
 raw:=a.client.BuildEdit(m.Info.Chat,"original",&wa.Message{ImageMessage:&wa.ImageMessage{Caption:new("nouvelle légende")}})
 edit:=(&events.Message{RawMessage:raw,Info:m.Info}).UnwrapRaw()
 edit.Info.ID="edit_event"
 edit.Info.Timestamp=m.Info.Timestamp.Add(time.Minute)
 a.record(edit,"")
 a.record(edit,"")
 a.record(m,"")
 _,r,e:=a.read(t.Context(),Query{Chat:group,Search:"nouvelle legende",Start:"2023-11-14",End:"2023-11-14"},false)
 if e!=nil || r.Total!=1 || r.Items[0].ID!="original" || r.Items[0].Time!=stamp(m.Info.Timestamp.Unix()) || r.Items[0].Edited=="" || r.Items[0].Attachment.Size!=82000 {t.Fatal(r,e)}
 if got:=get(t,a,"original","","inaccessible");got.Caption!="nouvelle légende"{t.Fatal(got)}
 countRows(t,a,"messages",1)
 countRows(t,a,"sync_versions",1)
}
func TestUnknownAndAliasReplay(t *testing.T){
 a:=fakeApp(t)
 a.save(voterPN,"","one","s","same",123,false)
 a.save(voterLID,"","one","s","same",123,false)
 a.save("32400000123@s.whatsapp.net","Unlisted Example","one","s","same",124,true)
 for key,want:=range map[string]int{"":2,"0400 00 01 23":1,"Unlisted Example":1,voterLID:1,voterPN:1,"missing":0}{
  _,r,e:=a.read(t.Context(),Query{Chat:key,Search:"same"},false)
  if e!=nil || r.Total!=want || r.Coverage=="" || r.Whole==nil && want!=0 {t.Fatal(key,r,e)}
 }
 for day,hours:=range map[string]int64{"2026-03-29":23,"2026-10-25":25}{
  l,h,e:=messageRange(Query{Start:day,End:day})
  if e!=nil || h-l!=hours*3600{t.Fatal(day,l,h,e)}
 }
}
func TestRecoverOffline(t *testing.T){
 t.Setenv("SYNC_RUN","")
 a:=fakeApp(t)
 a.save(group,"","anchor","s","out",10,true)
 a.event(&events.Disconnected{})
 if err:=a.planRecovery();err!=nil{t.Fatal(err)}
 calls:=0
 attempt:=func(i types.MessageInfo)error{
  calls++
  if !i.IsFromMe || i.ID!="anchor" || i.Chat.String()!=group{t.Fatal(i)}
  if calls==1{return errors.New("offline")}
  a.save(group,"","old","s","in",5,false)
  a.historyArrived(group)
  return nil
 }
 for range 3 {
  if _,err:=a.db.Exec("UPDATE sync_jobs SET due=0");err!=nil{t.Fatal(err)}
  if err:=a.recoverOne(attempt);err!=nil{t.Fatal(err)}
 }
 a.auditIndex()
 _,r,err:=a.syncStatus(t.Context(),nil,syncInput{Chat:group})
 if err!=nil || calls!=2 || r.Pending!=0 || r.Errors==0 || r.Check=="" || r.Complete || r.Indexed=="" {t.Fatal(calls,r,err)}
 countRows(t,a,"messages",2)
}
