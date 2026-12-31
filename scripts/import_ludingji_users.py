#!/usr/bin/env python3
"""
Batch import iconic characters from Jin Yong's 《鹿鼎记》 into OpenIM:
  1. Register users via chat-api POST /account/register (with DiceBear avatar URLs)
  2. Optionally make all imported users mutual friends (--mutual-friends)
  3. Optionally create faction groups with the first member as owner (--create-groups)

Default mode is --dry-run (no HTTP requests sent).
Pass --apply to actually execute imports.

Example:
    python3 chat/scripts/import_ludingji_users.py
    python3 chat/scripts/import_ludingji_users.py \
        --api http://127.0.0.1:10008 \
        --im-api http://127.0.0.1:10002 \
        --mutual-friends \
        --create-groups \
        --apply
"""

from __future__ import annotations

import argparse
import hashlib
import json
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Dict, List, Tuple

# List of (group_name, [(nickname, gender), ...]) where gender: 1 = male, 2 = female.
# The first member in each faction becomes that group's owner.
FACTIONS: List[Tuple[str, List[Tuple[str, int]]]] = [
    (
        "韦小宝与七位夫人",
        [
            ("韦小宝", 1),
            ("建宁公主", 2),
            ("双儿", 2),
            ("阿珂", 2),
            ("苏荃", 2),
            ("沐剑屏", 2),
            ("方怡", 2),
            ("曾柔", 2),
        ],
    ),
    (
        "皇宫与朝廷",
        [
            ("康熙", 1),
            ("太后", 2),
            ("海大富", 1),
            ("鳌拜", 1),
            ("索额图", 1),
            ("康亲王", 1),
            ("多隆", 1),
            ("张康年", 1),
            ("赵齐贤", 1),
            ("施琅", 1),
            ("赵良栋", 1),
            ("王进宝", 1),
            ("孙思克", 1),
            ("张勇", 1),
            ("穆里玛", 1),
            ("纳兰明珠", 1),
            ("吴之荣", 1),
            ("毛东珠", 2),
            ("柳燕", 2),
            ("陶红英", 2),
            ("蕊初", 2),
            ("太皇太后", 2),
        ],
    ),
    (
        "韦府家眷与师门",
        [
            ("韦春芳", 2),
            ("韦虎头", 1),
            ("韦铜锤", 1),
            ("韦双双", 2),
            ("茅十八", 1),
            ("九难师太", 2),
            ("陈圆圆", 2),
            ("阿琪", 2),
        ],
    ),
    (
        "天地会",
        [
            ("陈近南", 1),
            ("风际中", 1),
            ("徐天川", 1),
            ("关安基", 1),
            ("钱老本", 1),
            ("玄贞道长", 1),
            ("李力世", 1),
            ("樊纲", 1),
            ("高彦超", 1),
            ("贾老六", 1),
            ("蔡德忠", 1),
            ("方大洪", 1),
            ("马超兴", 1),
            ("胡德帝", 1),
            ("李式开", 1),
        ],
    ),
    (
        "神龙教",
        [
            ("洪安通", 1),
            ("胖头陀", 1),
            ("瘦头陀", 1),
            ("陆高轩", 1),
            ("张淡月", 1),
            ("无根道人", 1),
            ("许雪亭", 1),
            ("钟志灵", 1),
            ("章老三", 1),
            ("何惕守", 2),
        ],
    ),
    (
        "沐王府",
        [
            ("沐剑声", 1),
            ("柳大洪", 1),
            ("吴立身", 1),
            ("敖彪", 1),
            ("白寒松", 1),
            ("白寒枫", 1),
            ("苏冈", 1),
            ("卢一峰", 1),
            ("庄允城", 1),
            ("庄三少奶", 2),
        ],
    ),
    (
        "平西王府与吴三桂阵营",
        [
            ("吴三桂", 1),
            ("吴应熊", 1),
            ("夏国相", 1),
            ("杨溢之", 1),
            ("马宝", 1),
            ("胡国柱", 1),
            ("巴朗星", 1),
        ],
    ),
    (
        "王屋派、少林、喇嘛教与江湖",
        [
            ("司徒伯雷", 1),
            ("司徒鹤", 1),
            ("归辛树", 1),
            ("归二娘", 2),
            ("归钟", 1),
            ("澄观", 1),
            ("澄心", 1),
            ("澄通", 1),
            ("晦聪", 1),
            ("桑结", 1),
            ("葛尔丹", 1),
            ("行痴", 1),
            ("玉林", 1),
            ("冯锡范", 1),
            ("郑克塽", 1),
            ("郑经", 1),
            ("刘国轩", 1),
            ("冯难敌", 1),
            ("胡逸之", 1),
            ("史松", 1),
            ("瑞栋", 1),
            ("齐元凯", 1),
            ("吴六奇", 1),
            ("查伊璜", 1),
            ("顾炎武", 1),
            ("黄宗羲", 1),
            ("吕留良", 1),
            ("李自成", 1),
        ],
    ),
    (
        "俄罗斯与周边",
        [
            ("苏菲亚", 2),
            ("高里津", 1),
            ("费要多罗", 1),
            ("图尔布青", 1),
            ("夏龙", 1),
            ("阿济赤", 1),
        ],
    ),
]


def flatten_unique_characters() -> List[Tuple[str, int]]:
    seen = set()
    out: List[Tuple[str, int]] = []
    for _, members in FACTIONS:
        for name, gender in members:
            if name not in seen:
                seen.add(name)
                out.append((name, gender))
    return out


def build_avatar_url(nickname: str, phone: str, style: str) -> str:
    if not style:
        return ""
    seed = urllib.parse.quote(f"payim-{phone}-{nickname}", safe="")
    return f"https://api.dicebear.com/9.x/{style}/png?seed={seed}&size=256"


def get_im_admin_token(
    im_api: str,
    im_secret: str,
    admin_user_id: str,
    timeout: int,
) -> str:
    url = f"{im_api.rstrip('/')}/auth/get_admin_token"
    payload = {"secret": im_secret, "userID": admin_user_id}
    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "operationID": f"admin_tok_{int(time.time() * 1000)}",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        res = json.loads(resp.read().decode("utf-8"))
    if res.get("errCode") != 0:
        raise RuntimeError(f"get_admin_token failed: {res}")
    return res["data"]["token"]


def import_friends(
    im_api: str,
    admin_token: str,
    owner_user_id: str,
    friend_user_ids: List[str],
    timeout: int,
) -> dict:
    url = f"{im_api.rstrip('/')}/friend/import_friend"
    payload = {
        "ownerUserID": owner_user_id,
        "friendUserIDs": friend_user_ids,
    }
    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "token": admin_token,
            "operationID": f"import_friend_{int(time.time() * 1000)}_{owner_user_id}",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def create_group(
    im_api: str,
    admin_token: str,
    group_id: str,
    group_name: str,
    owner_user_id: str,
    member_user_ids: List[str],
    timeout: int,
) -> dict:
    url = f"{im_api.rstrip('/')}/group/create_group"
    payload = {
        "memberUserIDs": member_user_ids,
        "adminUserIDs": [],
        "ownerUserID": owner_user_id,
        "groupInfo": {
            "groupID": group_id,
            "groupName": group_name,
            "groupType": 2,  # Working group (matches OpenIM standard)
            "faceURL": "",
            "introduction": f"《鹿鼎记》· {group_name}",
        },
    }
    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "token": admin_token,
            "operationID": f"create_group_{int(time.time() * 1000)}_{group_id}",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def register_one(
    api_base: str,
    phone: str,
    password_md5: str,
    nickname: str,
    gender: int,
    face_url: str,
    verify_code: str,
    timeout: int,
) -> dict:
    url = f"{api_base.rstrip('/')}/account/register"
    payload = {
        "verifyCode": verify_code,
        "platform": 5,  # Web/Generic
        "autoLogin": False,
        "user": {
            "nickname": nickname,
            "faceURL": face_url,
            "birth": 0,
            "gender": gender,
            "areaCode": "+86",
            "phoneNumber": phone,
            "password": password_md5,
        },
    }
    data = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=data,
        headers={
            "Content-Type": "application/json",
            "operationID": f"import_{int(time.time() * 1000)}_{phone}",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def main() -> int:
    parser = argparse.ArgumentParser(description="Import 《鹿鼎记》 characters & faction groups into OpenIM.")
    parser.add_argument("--api", default="http://127.0.0.1:10008", help="chat-api base URL")
    parser.add_argument("--phone-start", type=int, default=1001, help="Starting short numeric account/phone (e.g. 1001..1114)")
    parser.add_argument("--password", default="666666", help="Plain password (hashed with MD5)")
    parser.add_argument("--verify-code", default="666666", help="Super verify code configured on chat server")
    parser.add_argument("--avatar-style", default="adventurer", help="DiceBear avatar style (empty to disable)")
    parser.add_argument("--mutual-friends", action="store_true", help="Make all imported users mutual friends")
    parser.add_argument("--create-groups", action="store_true", help="Create faction groups with first member as owner")
    parser.add_argument("--im-api", default="http://127.0.0.1:10002", help="OpenIM server API base URL")
    parser.add_argument("--im-secret", default="openIM123", help="OpenIM admin secret")
    parser.add_argument("--im-admin-user", default="imAdmin", help="OpenIM admin userID")
    parser.add_argument("--delay", type=float, default=0.08, help="Delay seconds between requests")
    parser.add_argument("--timeout", type=int, default=10, help="HTTP timeout seconds")
    parser.add_argument("--apply", action="store_true", help="Actually send HTTP requests")
    args = parser.parse_args()

    roster = flatten_unique_characters()
    password_md5 = hashlib.md5(args.password.encode("utf-8")).hexdigest()

    print(f"Total unique 《鹿鼎记》 characters: {len(roster)}")
    print(f"Total faction groups: {len(FACTIONS)}")
    print(f"Target chat-api: {args.api}/account/register")
    print(f"Mode: {'APPLY' if args.apply else 'DRY-RUN (no requests sent)'}")
    print(f"Phone range: {args.phone_start} ~ {args.phone_start + len(roster) - 1}")
    print(f"Default login password: {args.password} (md5={password_md5})")
    print(f"Avatar style: {args.avatar_style or 'disabled'}")
    print(f"Mutual friends: {'ON' if args.mutual_friends else 'OFF'}")
    print(f"Create groups: {'ON' if args.create_groups else 'OFF'}")
    print("-" * 60)

    if not args.apply:
        for gi, (gname, members) in enumerate(FACTIONS, start=1):
            owner_name = members[0][0]
            print(f"[群 {gi:02d}] ludingji_g{gi:02d}  {gname} ({len(members)} 人，群主: {owner_name})")
        print("-" * 60)
        for idx, (name, gender) in enumerate(roster, start=1):
            phone = str(args.phone_start + idx - 1)
            g_label = "男" if gender == 1 else "女"
            avatar_url = build_avatar_url(name, phone, args.avatar_style)
            print(f"{idx:03d}. {phone}  {name} ({g_label})  {avatar_url}")
        print("-" * 60)
        print("Review complete. Re-run with --apply (plus --mutual-friends / --create-groups) to import.")
        return 0

    ok_count = 0
    skip_count = 0
    fail_count = 0
    name_to_uid: Dict[str, str] = {}

    for idx, (name, gender) in enumerate(roster, start=1):
        phone = str(args.phone_start + idx - 1)
        face_url = build_avatar_url(name, phone, args.avatar_style)
        try:
            res = register_one(
                api_base=args.api,
                phone=phone,
                password_md5=password_md5,
                nickname=name,
                gender=gender,
                face_url=face_url,
                verify_code=args.verify_code,
                timeout=args.timeout,
            )
            err_code = res.get("errCode")
            err_msg = res.get("errMsg", "")
            if err_code == 0:
                uid = (res.get("data") or {}).get("userID", "")
                if uid:
                    name_to_uid[name] = uid
                ok_count += 1
                print(f"[OK]   {idx:03d} {phone} {name} -> userID={uid}")
            elif err_code in (20002, 20004) or "already" in err_msg.lower() or "已注册" in err_msg:
                skip_count += 1
                print(f"[SKIP] {idx:03d} {phone} {name} ({err_code}: {err_msg})")
            else:
                fail_count += 1
                print(f"[FAIL] {idx:03d} {phone} {name} ({err_code}: {err_msg})")
        except urllib.error.HTTPError as e:
            fail_count += 1
            body = e.read().decode("utf-8", errors="replace")
            print(f"[HTTP {e.code}] {idx:03d} {phone} {name}: {body}")
        except Exception as e:
            fail_count += 1
            print(f"[ERR]  {idx:03d} {phone} {name}: {e}")
        if args.delay > 0:
            time.sleep(args.delay)

    print("-" * 60)
    print(f"Users done. ok={ok_count}, skipped={skip_count}, failed={fail_count}")

    if not args.mutual_friends and not args.create_groups:
        return 0 if fail_count == 0 else 1

    try:
        admin_token = get_im_admin_token(
            im_api=args.im_api,
            im_secret=args.im_secret,
            admin_user_id=args.im_admin_user,
            timeout=args.timeout,
        )
    except Exception as e:
        print(f"[FAIL] get_admin_token: {e}")
        return 1

    friend_fail = 0
    if args.mutual_friends:
        all_uids = list(name_to_uid.values())
        if len(all_uids) >= 2:
            print(f"Importing mutual friendships for {len(all_uids)} users via {args.im_api} ...")
            friend_ok = 0
            for i, owner_id in enumerate(all_uids, start=1):
                others = [u for u in all_uids if u != owner_id]
                try:
                    res = import_friends(
                        im_api=args.im_api,
                        admin_token=admin_token,
                        owner_user_id=owner_id,
                        friend_user_ids=others,
                        timeout=args.timeout,
                    )
                    if res.get("errCode") == 0:
                        friend_ok += 1
                        print(f"[FRIEND OK]   {i:03d}/{len(all_uids)} {owner_id} (+{len(others)})")
                    else:
                        friend_fail += 1
                        print(f"[FRIEND FAIL] {i:03d}/{len(all_uids)} {owner_id}: {res}")
                except Exception as e:
                    friend_fail += 1
                    print(f"[FRIEND ERR]  {i:03d}/{len(all_uids)} {owner_id}: {e}")
                if args.delay > 0:
                    time.sleep(args.delay)
            print(f"Mutual friends done. ok={friend_ok}, failed={friend_fail}")

    group_fail = 0
    core_members = ["韦小宝", "康熙", "陈近南"]
    if args.create_groups:
        print(f"Creating {len(FACTIONS)} faction groups + all-hands group via {args.im_api} ...")
        group_ok = 0
        group_skip = 0
        for gi, (gname, members) in enumerate(FACTIONS, start=1):
            group_id = f"ludingji_g{gi:02d}"
            ordered_names = [name for name, _ in members]
            for extra in core_members:
                if extra not in ordered_names:
                    ordered_names.append(extra)
            uids = [name_to_uid[name] for name in ordered_names if name in name_to_uid]
            if not uids:
                print(f"[GROUP SKIP] {group_id} {gname} (no resolved userIDs)")
                group_skip += 1
                continue
            owner_uid = uids[0]
            member_uids = uids[1:]
            try:
                res = create_group(
                    im_api=args.im_api,
                    admin_token=admin_token,
                    group_id=group_id,
                    group_name=gname,
                    owner_user_id=owner_uid,
                    member_user_ids=member_uids,
                    timeout=args.timeout,
                )
                err_code = res.get("errCode")
                err_msg = res.get("errMsg", "")
                if err_code == 0:
                    group_ok += 1
                    print(f"[GROUP OK]   {group_id} {gname} (owner={owner_uid}, members={len(member_uids)})")
                elif "exist" in err_msg.lower() or "已存在" in err_msg:
                    group_skip += 1
                    print(f"[GROUP SKIP] {group_id} {gname} ({err_code}: {err_msg})")
                else:
                    group_fail += 1
                    print(f"[GROUP FAIL] {group_id} {gname} ({err_code}: {err_msg})")
            except Exception as e:
                group_fail += 1
                print(f"[GROUP ERR]  {group_id} {gname}: {e}")
            if args.delay > 0:
                time.sleep(args.delay)

        # Create the all-hands group containing every imported character.
        all_uids = list(name_to_uid.values())
        if all_uids:
            all_owner = name_to_uid.get("韦小宝", all_uids[0])
            all_members = [u for u in all_uids if u != all_owner]
            try:
                res = create_group(
                    im_api=args.im_api,
                    admin_token=admin_token,
                    group_id="ludingji_all",
                    group_name="鹿鼎记全员大会",
                    owner_user_id=all_owner,
                    member_user_ids=all_members,
                    timeout=args.timeout,
                )
                err_code = res.get("errCode")
                err_msg = res.get("errMsg", "")
                if err_code == 0:
                    group_ok += 1
                    print(f"[GROUP OK]   ludingji_all 鹿鼎记全员大会 (owner={all_owner}, members={len(all_members)})")
                elif "exist" in err_msg.lower() or "已存在" in err_msg:
                    group_skip += 1
                    print(f"[GROUP SKIP] ludingji_all 鹿鼎记全员大会 ({err_code}: {err_msg})")
                else:
                    group_fail += 1
                    print(f"[GROUP FAIL] ludingji_all 鹿鼎记全员大会 ({err_code}: {err_msg})")
            except Exception as e:
                group_fail += 1
                print(f"[GROUP ERR]  ludingji_all 鹿鼎记全员大会: {e}")

        print(f"Groups done. ok={group_ok}, skipped={group_skip}, failed={group_fail}")

    return 0 if (fail_count == 0 and friend_fail == 0 and group_fail == 0) else 1


if __name__ == "__main__":
    sys.exit(main())
