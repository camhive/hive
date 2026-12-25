"""Draws the synthetic scene of README.md: python3 draw.py OUT.ppm (numpy)."""
import sys, numpy as np
W,H,SS=640,360,4
yy,xx=np.mgrid[0:H*SS,0:W*SS]/SS
img=np.zeros((H*SS,W*SS,3),np.float32)
def paint(mask,rgb,shade=None):
    c=np.array(rgb,np.float32)
    img[mask]=c if shade is None else c*shade[mask][:,None]
wall=yy<230
paint(wall,(170,178,186),1-0.25*xx/W); paint(~wall,(120,112,100),0.7+0.5*(yy-230)/130)
# door and window
paint((xx>60)&(xx<130)&(yy>70)&(yy<230),(96,66,44)); paint((xx>470)&(xx<580)&(yy>70)&(yy<150),(60,90,130)); paint((xx>522)&(xx<528)&(yy>70)&(yy<150),(225,225,225))
def ell(cx,cy,rx,ry): return ((xx-cx)/rx)**2+((yy-cy)/ry)**2<1
def limb(x0,y0,x1,y1,r0,r1):
    dx,dy=x1-x0,y1-y0; t=np.clip(((xx-x0)*dx+(yy-y0)*dy)/(dx*dx+dy*dy),0,1)
    return np.hypot(xx-x0-t*dx,yy-y0-t*dy)<r0+(r1-r0)*t
cx=300
sh=np.clip(1.15-0.45*(xx-(cx-35))/70,0.55,1.2)
paint(ell(cx+15,338,70,8),(70,65,58))
for a in [((cx-10,205,cx-22,268,15,11),(cx-22,268,cx-26,325,11,8)),((cx+10,205,cx+20,268,15,11),(cx+20,268,cx+28,322,11,8))]:
    for l in a: paint(limb(*l),(45,55,90),sh)
paint(ell(cx-32,331,15,6),(35,30,30)); paint(ell(cx+35,328,15,6),(35,30,30))
paint(limb(cx+26,118,cx+40,165,10,8),(150,40,35),sh); paint(limb(cx+40,165,cx+34,205,8,7),(150,40,35),sh); paint(ell(cx+33,212,7,8),(205,160,130),sh)
paint(limb(cx-1,120,cx,200,27,22)|limb(cx-20,115,cx+20,115,11,11),(180,48,40),sh)
paint(limb(cx-28,118,cx-42,165,10,8),(165,44,38),sh); paint(limb(cx-42,165,cx-38,205,8,7),(165,44,38),sh); paint(ell(cx-37,212,7,8),(215,170,140),sh)
paint(limb(cx,92,cx,104,8,9),(200,155,125),sh)
paint(ell(cx,74,17,22),(222,178,148),sh)
paint(ell(cx,62,19,16)&(yy<68),(60,40,28)); 
paint(ell(cx-7,74,2.4,1.6)|ell(cx+7,74,2.4,1.6),(40,30,30)); paint(ell(cx,86,6,1.6),(150,80,75))
out=np.clip(img.reshape(H,SS,W,SS,3).mean((1,3))+0.5,0,255).astype(np.uint8)
open(sys.argv[1],"wb").write(b"P6\n640 360\n255\n"+out.tobytes())
