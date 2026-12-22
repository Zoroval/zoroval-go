"""Writes testdata/python_redaction.json.gz: random texts and what the Python SDK makes of them.

Run from the repo root after level1.json changes:
    python testdata/python_redaction.py path/to/zoroval-python/src
"""
import gzip,json,random,sys
sys.path.insert(0,sys.argv[1])
from zoroval._redact import redact_value
c=json.load(open('testdata/level1_corpus.json')); random.seed(7)
base=[s['text'] for k in('must_redact','must_keep') for s in c[k]]
bits=['+','-',' ','.','@','/','\n','phone ','order ','sk-','4111111111111111','9876543210','2345','é','\u200b','９','फोन ','a','Z','_',',','a@b.com','+91 ','0','Bearer ','eyJ']
out=[]
for i in range(8000):
    t=random.choice(base)
    for _ in range(random.randint(1,4)):
        r=random.random(); p=random.randint(0,len(t)); 
        if r<.4: t=t[:p]+random.choice(bits)+t[p:]
        elif r<.6: t=t[:p]+t[p+random.randint(1,3):]
        elif r<.8: q=random.choice(base); t=t[:p]+q[random.randint(0,len(q)):]
        else: t=t+random.choice(['',' ','-','.'])+random.choice(base)
    key=random.choice(['text','phone','pnr','order_id','user_mobile','aadhaar','note'])
    out.append([key,t,redact_value({key:t})[key]])
with gzip.GzipFile('testdata/python_redaction.json.gz','wb',mtime=0) as f: f.write(json.dumps(out).encode())
print(len(out),'texts,',sum(a!=b for _,a,b in out),'changed')
