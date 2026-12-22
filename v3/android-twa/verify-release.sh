#!/usr/bin/env bash
# Requires the M1-52 toolchain and SDK command-line tools (APK Analyzer).
# After the offline build, stage the APK and DAL JSON outside Git (absolute, 0600):
#   DF_TWA_BUILD_CONFIG="$CONFIG" ./verify-release.sh "$APK" "$DAL" >"$RECEIPT"
# Or supply -PtwaConfig=/absolute/path as the first argument instead of the env var.
# Use umask 077 for the receipt. This gate never installs or publishes anything.
set -euo pipefail
umask 077
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
checkout=$(cd ../.. && pwd -P)
work=$(mktemp -d /tmp/twa-verify.XXXXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
trap 'exit 1' HUP INT TERM
sdk=${ANDROID_HOME:?Android SDK required}
bin=$sdk/build-tools/36.0.0
jdk=${JAVA_HOME:?JDK 17 required}/bin
merged=$PWD/app/build/intermediates/merged_manifests/release/processReleaseManifest/AndroidManifest.xml
cp=$work:$sdk/cmdline-tools/latest/lib/apkanalyzer-classpath.jar

# Use the JDK's Properties/KeyStore implementations and the SDK's APK Analyzer
# binary resource reader. Never source a properties file or grep an XML dump.
cat >"$work/Gate.java" <<'JAVA'
import com.google.devrel.gmscore.tools.apk.arsc.*;
import com.google.gson.stream.*;
import java.io.*;
import java.nio.file.*;
import java.security.*;
import java.util.*;
import java.util.regex.*;
import java.util.zip.ZipFile;
import javax.lang.model.SourceVersion;
import javax.xml.parsers.*;
import org.w3c.dom.*;
import static java.nio.charset.StandardCharsets.UTF_8;
import static java.nio.file.LinkOption.NOFOLLOW_LINKS;

class Gate {
    static final String ANDROID = "http://schemas.android.com/apk/res/android";
    static final String TRUSTED = "com.google.androidbrowserhelper.trusted.";
    static final String LAUNCH = TRUSTED + "LauncherActivity", MANAGE = TRUSTED + "ManageDataLauncherActivity";
    static final String META = "android.support.customtabs.trusted.";
    static final String FILES = "androidx.core.content.FileProvider";
    static final String RELATION = "delegate_permission/common.handle_all_urls";
    static final Path TOOLS = Path.of(System.getenv("ANDROID_HOME"), "build-tools/36.0.0");
    static final Pattern L1 = Pattern.compile("(?i)l1test|\\.invalid|-l1");
    static final HexFormat HEX = HexFormat.of().withUpperCase();
    static final HexFormat COLON = HEX.withDelimiter(":");
    static class Rejected extends RuntimeException { Rejected(String rule) { super(rule); } }
    static void check(boolean ok, String rule) { if (!ok) throw new Rejected(rule); }

    // Snapshot private inputs. Neither filenames, signer DNs, private properties nor
    // tool diagnostics are suitable for release logs.
    static byte[] read(Path p, int max) throws Exception {
        check(p.isAbsolute() && p.equals(p.toRealPath()) && !p.startsWith(Path.of(System.getProperty("gate.checkout"))), "path");
        for (Path d = p.getParent(); d != null; d = d.getParent())
            check(Files.notExists(d.resolve(".git"), NOFOLLOW_LINKS) &&
                !(Files.exists(d.resolve("HEAD")) && Files.isDirectory(d.resolve("objects"))), "path");
        String fields = "unix:isRegularFile,uid,mode,nlink,size,ctime,fileKey";
        var attrs = Files.readAttributes(p, fields, NOFOLLOW_LINKS);
        check((boolean)attrs.get("isRegularFile") && (int)attrs.get("nlink") == 1 &&
            (int)attrs.get("uid") == new com.sun.security.auth.module.UnixSystem().getUid() &&
            ((int)attrs.get("mode") & 07777) == 0600 && (long)attrs.get("size") > 0 &&
            (long)attrs.get("size") <= max, "private-file");
        try (var in = Files.newInputStream(p, NOFOLLOW_LINKS)) {
            byte[] bytes = in.readNBytes(max + 1);
            check(bytes.length == (long)attrs.get("size") && attrs.equals(Files.readAttributes(p, fields, NOFOLLOW_LINKS)), "changed");
            return bytes;
        }
    }
    static String text(Path p) throws Exception {
        return UTF_8.newDecoder().decode(java.nio.ByteBuffer.wrap(read(p, 65536))).toString();
    }
    static Properties properties(Path path, String... extra) throws Exception {
        Properties p = new Properties() {
            public synchronized Object put(Object k, Object v) {
                check(!containsKey(k) && !v.toString().isBlank() && v.equals(v.toString().strip()) &&
                    !v.toString().matches("(?s).*\\p{Cntrl}.*"), "properties");
                return super.put(k, v);
            }
        };
        p.load(new StringReader(text(path)));
        var keys = new HashSet<>(List.of("appId", "twaHost", "versionName", "versionCode"));
        keys.addAll(List.of(extra));
        check(p.keySet().equals(keys), "properties");
        return p;
    }
    record Identity(String id, String host, String version, String code) {
        Identity(Properties p) { this(p.getProperty("appId"), p.getProperty("twaHost"),
            p.getProperty("versionName"), p.getProperty("versionCode")); }
        void rejectMarkers() {
            for (String s : List.of(id, host, version)) check(!L1.matcher(s).find(), "L1-marker");
        }
    }
    static Identity approved(Properties cfg, Properties manifest) {
        Identity release = new Identity(cfg);
        release.rejectMarkers();
        check(release.equals(new Identity(manifest)), "approval");
        check(release.id.length() <= 223 && SourceVersion.isName(release.id) &&
            release.id.matches("[a-zA-Z][a-zA-Z0-9_]*(\\.[a-zA-Z][a-zA-Z0-9_]*)+"), "package");
        String[] labels = release.host.split("\\.", -1);
        check(release.host.length() <= 253 && labels.length > 1 && labels[labels.length-1].matches(".*[a-z].*"), "host");
        for (String label : labels) check(label.matches("[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?"), "host");
        String previous = manifest.getProperty("previousVersionCode");
        check(release.version.equals("0.3.5") && release.code.equals("3005") &&
            previous.matches("0|[1-9][0-9]{0,9}") && Long.parseLong(previous) < 3005, "version");
        return release;
    }
    static char[] password(String path) throws Exception {
        String s = text(Path.of(path)).replaceFirst("\\r?\\n\\z", "");
        check(!s.isBlank() && s.chars().noneMatch(c -> c == 0 || c == '\r' || c == '\n'), "password-file");
        return s.toCharArray();
    }
    static byte[] digest(byte[] b) throws Exception { return MessageDigest.getInstance("SHA-256").digest(b); }
    static String tool(String rule, String... args) throws Exception {
        args[0] = TOOLS.resolve(args[0]).toString();
        var proc = new ProcessBuilder(args).redirectError(ProcessBuilder.Redirect.DISCARD).start();
        String output = new String(proc.getInputStream().readAllBytes(), UTF_8);
        check(proc.waitFor() == 0, rule);
        return output;
    }
    record Signer(String cert, String schemes) {}
    static Signer signature(Path apk, Properties cfg) throws Exception {
        // API 24-27 require v2 for whole-file integrity. AGP 9.5.3 defaults to
        // v2 for this minSdk; apksigner must also verify v3 when present.
        String out = tool("signature", "apksigner", "verify", "--verbose", "--print-certs",
            "--min-sdk-version", "24", "--max-sdk-version", "36", apk.toString());
        var lines = out.lines().toList();
        String v3 = "Verified using v3 scheme (APK Signature Scheme v3): ";
        check(lines.contains("Verified using v2 scheme (APK Signature Scheme v2): true") &&
            (lines.contains(v3 + "true") || lines.contains(v3 + "false")), "scheme");
        Matcher m = Pattern.compile("(?m)^Signer #\\d+ certificate SHA-256 digest: ([0-9a-fA-F]{64})$").matcher(out);
        check(m.find(), "signer");
        String cert = COLON.formatHex(HEX.parseHex(m.group(1)));
        check(!m.find() && lines.contains("Number of signers: 1"), "signer");
        tool("alignment", "zipalign", "-c", "4", apk.toString());
        KeyStore store = KeyStore.getInstance(KeyStore.getDefaultType());
        store.load(new ByteArrayInputStream(read(Path.of(cfg.getProperty("keystorePath")), 16 << 20)),
            password(cfg.getProperty("keystorePasswordFile")));
        String alias = cfg.getProperty("keystoreAlias");
        check(store.getKey(alias, password(cfg.getProperty("keyPasswordFile"))) instanceof PrivateKey &&
            cert.equals(COLON.formatHex(digest(store.getCertificate(alias).getEncoded()))), "certificate");
        return new Signer(cert, lines.contains(v3 + "true") ? "v2+v3" : "v2");
    }

    // Strict DAL subset: arrays, objects with unique keys, and strings only.
    static Object json(JsonReader r) throws IOException {
        switch (r.peek()) {
            case STRING:
                String s = r.nextString();
                // Only fingerprint hex is case insensitive, never the package or relation.
                return s.matches("(?i)([0-9a-f]{2}:){31}[0-9a-f]{2}") ? s.toUpperCase(Locale.ROOT) : s;
            case BEGIN_ARRAY:
                var a = new ArrayList<>(); r.beginArray();
                while (r.hasNext()) a.add(json(r));
                r.endArray(); return a;
            case BEGIN_OBJECT:
                var o = new HashMap<String,Object>(); r.beginObject();
                while (r.hasNext()) check(o.put(r.nextName(), json(r)) == null, "DAL");
                r.endObject(); return o;
            default: throw new Rejected("DAL");
        }
    }
    static void statement(String raw, Map<String,?> target) throws IOException {
        try (var r = new JsonReader(new StringReader(raw))) {
            check(List.of(Map.of("relation", List.of(RELATION), "target", target)).equals(json(r)) &&
                r.peek() == JsonToken.END_DOCUMENT, "DAL");
        }
    }

    static List<Element> children(Element e, String tag) {
        var result = new ArrayList<Element>();
        for (Node n = e.getFirstChild(); n != null; n = n.getNextSibling())
            if (n instanceof Element item && (tag == null || tag.equals(item.getTagName()))) result.add(item);
        return result;
    }
    static String attr(Element e, String key) { return e.getAttributeNS(ANDROID, key); }
    static Element one(Element e, String tag, String name) {
        var items = children(e, tag);
        if (name != null) items.removeIf(i -> !name.equals(attr(i,"name")));
        check(items.size() == 1, "manifest-element");
        return items.get(0);
    }
    static void meta(Element e, String key, String type, String value) {
        var item = one(e, "meta-data", key);
        check(value.equals(attr(item, type)) && item.getAttributes().getLength() == 2, "metadata");
    }
    static void manifest(Element root, Identity expected, boolean release) {
        Element sdk = one(root, "uses-sdk", null);
        check(root.getTagName().equals("manifest") && attr(sdk, "minSdkVersion").equals("24") &&
            attr(sdk, "targetSdkVersion").equals("36"), "sdk");
        Element app = one(root, "application", null), launch = one(app, "activity", LAUNCH);
        var filters = children(launch, "intent-filter");
        check(filters.size() == 2, "filters");
        String host = null;
        for (var filter : filters) {
            String action = attr(one(filter, "action", null), "name");
            if (action.equals("android.intent.action.MAIN")) {
                one(filter, "category", "android.intent.category.LAUNCHER");
                check(children(filter, null).size() == 2, "main");
            } else {
                check(host == null && action.equals("android.intent.action.VIEW") && attr(filter, "autoVerify").equals("true") &&
                    children(filter, null).size() == 4, "autoVerify");
                one(filter, "category", "android.intent.category.DEFAULT");
                one(filter, "category", "android.intent.category.BROWSABLE");
                var data = one(filter, "data", null);
                check(attr(data, "scheme").equals("https") && data.getAttributes().getLength() == 2, "https");
                host = attr(data, "host");
            }
        }
        check(host != null, "host");
        var actual = new Identity(root.getAttribute("package"), host, attr(root, "versionName"), attr(root, "versionCode"));
        if (release) actual.rejectMarkers();
        check(actual.equals(expected) && !root.hasAttributeNS(ANDROID, "versionCodeMajor"), "identity");
        var components = new HashMap<>(Map.of("activity:" + LAUNCH, "true", "activity:" + MANAGE, "false",
            "provider:" + FILES, "false", "provider:androidx.startup.InitializationProvider", "false"));
        for (var e : children(app, null)) {
            if (e.getTagName().equals("meta-data")) continue;
            String key = e.getTagName() + ":" + attr(e,"name");
            check(attr(e,"exported").equals(components.remove(key)) &&
                (e == launch || children(e, "intent-filter").isEmpty()), "exports");
        }
        check(attr(app, "allowBackup").equals("false") && attr(app, "fullBackupContent").equals("false") &&
            attr(app, "dataExtractionRules").equals("@xml/data_extraction_rules") &&
            !attr(app, "debuggable").equals("true") && !attr(app, "testOnly").equals("true"), "application");
        String url = "https://" + host + "/", authority = actual.id + ".fileprovider";
        meta(app, "asset_statements", "resource", "@string/asset_statements");
        meta(one(app, "activity", MANAGE), META + "MANAGE_SPACE_URL", "value", url);
        check(Set.of("adjustResize", "16").contains(attr(launch, "windowSoftInputMode")) &&
            children(launch, "meta-data").size() == 10, "launcher");
        meta(launch, META + "DEFAULT_URL", "value", url);
        meta(launch, META + "FALLBACK_STRATEGY", "value", "customtabs");
        meta(launch, META + "FILE_PROVIDER_AUTHORITY", "value", authority);
        meta(launch, META + "SPLASH_SCREEN_FADE_OUT_DURATION", "value", "@integer/splash_screen_fade_out_duration");
        Map.of("STATUS_BAR_COLOR", "@color/color_primary", "STATUS_BAR_COLOR_DARK", "@color/color_primary_dark",
            "NAVIGATION_BAR_COLOR", "@color/navigation_color", "NAVIGATION_BAR_COLOR_DARK", "@color/navigation_color_dark",
            "SPLASH_IMAGE_DRAWABLE", "@drawable/splash", "SPLASH_SCREEN_BACKGROUND_COLOR", "@color/splash_background")
            .forEach((key, value) -> meta(launch, META + key, "resource", value));
        var files = one(app, "provider", FILES);
        check(attr(files,"authorities").equals(authority) && attr(files,"grantUriPermissions").equals("true") &&
            children(files, null).size() == 1, "provider");
        meta(files, "android.support.FILE_PROVIDER_PATHS", "resource", "@xml/file_paths");
    }
    static void rules(Element paths, Element extraction) {
        var splash = one(paths, "files-path", null);
        check(paths.getTagName().equals("paths") && children(paths, null).size() == 1 &&
            splash.getAttribute("path").equals("twa_splash/") && splash.getAttribute("name").equals("splash") &&
            children(splash, null).isEmpty(), "splash-path");
        check(extraction.getTagName().equals("data-extraction-rules") && children(extraction,null).size() == 2, "extraction");
        for (String mode : List.of("cloud-backup", "device-transfer")) {
            var domains = new HashSet<>(List.of("root", "file", "database", "sharedpref", "external",
                "device_root", "device_file", "device_database", "device_sharedpref"));
            for (var e : children(one(extraction, mode, null), null))
                check(e.getTagName().equals("exclude") && e.getAttribute("path").equals(".") &&
                    domains.remove(e.getAttribute("domain")), "extraction");
            check(domains.isEmpty(), "extraction");
        }
    }

    // Resolve typed APK attributes and resource IDs, not raw strings or guessed
    // res/ paths. AGP may shorten file names in the packaged resource table.
    static final DocumentBuilderFactory XML = DocumentBuilderFactory.newInstance();
    static Element binary(ZipFile apk, String path, Map<Integer,String> ids) throws Exception {
        var chunks = BinaryResourceFile.fromInputStream(apk.getInputStream(apk.getEntry(path))).getChunks();
        check(chunks.size() == 1, "binary-xml");
        var xml = (XmlChunk)chunks.get(0);
        var doc = XML.newDocumentBuilder().newDocument();
        Node current = doc;
        for (var child : xml.getChunks().values()) {
            if (child instanceof XmlStartElementChunk tag) {
                var e = doc.createElement(tag.getName());
                current = current.appendChild(e);
                for (var a : tag.getAttributes()) {
                    var v = a.typedValue();
                    String value = switch (v.type()) {
                        case STRING -> xml.getString(v.data());
                        case REFERENCE -> ids.getOrDefault(v.data(), "@unknown");
                        case INT_BOOLEAN -> Boolean.toString(v.data() != 0);
                        case INT_HEX, INT_DEC -> Integer.toString(v.data());
                        default -> "?";
                    };
                    e.setAttributeNS(a.namespace(), a.name(), value);
                }
            } else if (child instanceof XmlEndElementChunk) current = current.getParentNode();
        }
        check(current == doc, "binary-xml");
        return doc.getDocumentElement();
    }
    static void inspect(Path file, Path merged, Identity expected, boolean release) throws Exception {
        XML.setNamespaceAware(true);
        XML.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true);
        manifest(XML.newDocumentBuilder().parse(merged.toFile()).getDocumentElement(), expected, release);
        try (var apk = new ZipFile(file.toFile())) {
            check(apk.stream().map(e -> e.getName()).distinct().count() == apk.size() && apk.getEntry("classes.dex") != null, "apk");
            var table = (ResourceTableChunk)BinaryResourceFile.fromInputStream(apk.getInputStream(apk.getEntry("resources.arsc"))).getChunks().get(0);
            check(table.getPackages().size() == 1, "resource-package");
            var pkg = table.getPackages().iterator().next();
            var ids = new HashMap<Integer,String>();
            var values = new HashMap<String,String>();
            var required = Set.of("@string/asset_statements", "@xml/file_paths", "@xml/data_extraction_rules");
            for (var type : pkg.getTypeChunks()) for (var entry : type.getEntries().entrySet()) {
                String key = "@" + type.getTypeName() + "/" + entry.getValue().key();
                ids.put(pkg.getId() << 24 | type.getId() << 16 | entry.getKey(), key);
                if (required.contains(key)) {
                    var value = entry.getValue().value();
                    check(type.getConfiguration().isDefault() && value.type() == BinaryResourceValue.Type.STRING &&
                        values.put(key, table.getStringPool().getString(value.data())) == null, "resource-override");
                }
            }
            manifest(binary(apk, "AndroidManifest.xml", ids), expected, release);
            check(pkg.getPackageName().equals(expected.id) && values.keySet().equals(required), "resources");
            rules(binary(apk, values.get("@xml/file_paths"), ids), binary(apk, values.get("@xml/data_extraction_rules"), ids));
            statement(values.get("@string/asset_statements"), Map.of("namespace", "web", "site", "https://" + expected.host));
        }
    }
    public static void main(String[] args) {
        try {
            Path merged = Path.of(args[0]);
            if (args.length == 2) { // Only a structural check of the unsigned build; never emits a receipt.
                inspect(Path.of(args[1]), merged, new Identity("io.darkfactory.l1test", "twa-l1.invalid", "0.3.5-l1", "1"), false);
                return;
            }
            Path config = Path.of(args[1]);
            var cfg = properties(config, "keystorePath", "keystoreAlias", "keystorePasswordFile", "keyPasswordFile");
            var expected = approved(cfg, properties(config.resolveSibling("twa-release.properties"), "previousVersionCode"));
            byte[] bytes = read(Path.of(args[2]), 64 << 20);
            Path copy = Files.write(Files.createTempFile(Path.of(args[4]), "candidate-", ".apk"), bytes);
            Signer signer = signature(copy, cfg);
            inspect(copy, merged, expected, true);
            String sha = HEX.formatHex(digest(bytes));
            check(!signer.cert.replace(":", "").equals(sha), "digest");
            statement(text(Path.of(args[3])), Map.of("namespace", "android_app", "package_name", expected.id,
                "sha256_cert_fingerprints", List.of(signer.cert)));
            System.out.printf("VERIFIED versionName=%s versionCode=%s bytes=%d apk_sha256=%s cert_der_sha256=%s schemes=%s%n",
                expected.version, expected.code, bytes.length, sha, signer.cert, signer.schemes);
        } catch (Rejected e) {
            System.err.println("REJECT: " + e.getMessage()); System.exit(1);
        } catch (Exception e) {
            System.err.println("REJECT: unreadable private input or artifact"); System.exit(1);
        }
    }
}
JAVA
"$jdk/javac" -proc:none -classpath "$cp" "$work/Gate.java"
inspect() { "$jdk/java" -Dgate.checkout="$checkout" -classpath "$cp" Gate "$@"; }

gate() {
    local manifest=$1 selector
    shift
    local env_keys=("${!DF_TWA_@}" "${!ORG_GRADLE_PROJECT_twa@}")
    if [[ $# == 2 && ${#env_keys[@]} == 1 && -n ${DF_TWA_BUILD_CONFIG:-} ]]; then
        selector=$DF_TWA_BUILD_CONFIG
    elif [[ $# == 3 && ${#env_keys[@]} == 0 && $1 == -PtwaConfig=/* ]]; then
        selector=${1#*=}
        shift
    else
        echo 'REJECT: mode' >&2
        return 1
    fi
    inspect "$manifest" "$selector" "$1" "$2" "$work"
}
if [[ $# != 1 || $1 != --self-test ]]; then
    gate "$merged" "$@"
    exit 0
fi

# L1: no production selectors, key material or distribution outputs. Build
# independent signed cases using the actual merged XML, app resources and DEX.
[[ -z ${!DF_TWA_@} && -z ${!ORG_GRADLE_PROJECT_twa@} ]] || exit 1
l1=$PWD/app/build/outputs/apk/release/app-release-unsigned.apk
inspect "$merged" "$l1"
echo 'PASS unsigned L1 structure (merged manifest and actual APK)'
# The merged_res values reference dependency files outside that directory.
# packageReleaseResources is the self-contained app set, including M1-52's DAL.
cp -R app/build/intermediates/packaged_res/release/packageReleaseResources "$work/res"
cd "$work"
values=$(<res/values/values.xml)
"$jdk/jar" xf "$l1" classes.dex
config=$work/build.properties
dal=$work/assetlinks.json
apk=$work/signed.apk
good=$work/approved.xml
app=org.example.app
host=app.example.test
relation=delegate_permission/common.handle_all_urls
od -An -N32 -tx1 /dev/urandom | tr -d ' \n' >pass
# PKCS12 uses the same password; apksigner consumes a line per file reference.
cp pass key.pass
"$jdk/keytool" -genkeypair -alias fixture -dname CN=fixture -validity 2 -keyalg EC -groupname secp256r1 \
    -keystore store.p12 -storetype PKCS12 -storepass:file pass -keypass:file key.pass -noprompt 2>/dev/null
fingerprint() { sha256sum | cut -d' ' -f1 | tr 'a-f' 'A-F' | fold -w2 | paste -sd:; }
cert=$("$jdk/keytool" -exportcert -alias fixture -keystore store.p12 -storepass:file pass | fingerprint)
printf -v identity 'appId=%s\ntwaHost=%s\nversionName=0.3.5\nversionCode=3005' "$app" "$host"
approve() { printf '%s\npreviousVersionCode=%s\n' "$1" "$2" >twa-release.properties; }
approve "$identity" 3004
printf '%s\nkeystorePath=%s/store.p12\nkeystoreAlias=fixture\nkeystorePasswordFile=%s/pass\nkeyPasswordFile=%s/key.pass\n' \
    "$identity" "$work" "$work" "$work" >"$config"
write_dal() {
    printf '[{"relation":["%s"],"target":{"namespace":"android_app","package_name":"%s","sha256_cert_fingerprints":["%s"]}}]\n' \
        "$relation" "$app" "$1" >"$dal"
}
write_dal "$cert"

sign() {
    "$bin/zipalign" -f 4 "$1" aligned.apk
    "$bin/apksigner" sign --ks store.p12 --ks-key-alias fixture --ks-pass file:pass --key-pass file:key.pass \
        --v1-signing-enabled false --v2-signing-enabled true --v3-signing-enabled "${2:-true}" --v4-signing-enabled false \
        --out "$apk" aligned.apk
}
pack() {
    "$bin/aapt2" compile --dir res -o compiled.zip
    "$bin/aapt2" link -I "$sdk/platforms/android-36/android.jar" --manifest AndroidManifest.xml compiled.zip -o unsigned.apk
    "$jdk/jar" uf unsigned.apk classes.dex
    sign unsigned.apk
}
fixture() {
    local xml
    xml=$(<"$merged")
    xml=${xml//io.darkfactory.l1test/$1}
    xml=${xml//twa-l1.invalid/$2}
    xml=${xml//0.3.5-l1/$3}
    xml=${xml/android:versionCode=\"1\"/android:versionCode=\"${4:-3005}\"}
    printf '%s\n' "$xml" >AndroidManifest.xml
    printf '%s\n' "${values//twa-l1.invalid/$2}" >res/values/values.xml
    pack
}
reject() {
    local rule=$1 name=$2 result
    shift 2
    if result=$(gate "$@" 2>&1) || [[ $result != "REJECT: $rule" ]]; then
        printf 'FAIL: %s (expected %s)\n' "$name" "$rule" >&2
        exit 1
    fi
    printf 'PASS reject %s (%s)\n' "$name" "$rule"
}
fixture "$app" "$host" 0.3.5
cp AndroidManifest.xml "$good"
selector=-PtwaConfig=$config
receipt=$(DF_TWA_BUILD_CONFIG=$config gate "$good" "$apk" "$dal")
[[ $receipt == "VERIFIED versionName=0.3.5 versionCode=3005 bytes=$(stat -c %s "$apk") apk_sha256=$(fingerprint <"$apk" | tr -d :) cert_der_sha256=$cert schemes=v2+v3" ]]
echo 'PASS private synthetic APK: zipalign, v2+v3, DER certificate, APK digest, merged/packed XML and DAL'
reject mode unsigned-mode "$good" "$selector" -PtwaUnsignedL1=true "$apk" "$dal"
reject signature unsigned-apk "$good" "$selector" "$work/aligned.apk" "$dal"
cp "$apk" tampered.apk
byte=$(od -An -tu1 -j1024 -N1 tampered.apk)
printf '%b' "\\$(printf '%03o' "$((byte ^ 1))")" | dd of=tampered.apk bs=1 seek=1024 conv=notrunc status=none
reject signature tampered-apk "$good" "$selector" "$work/tampered.apk" "$dal"
xml=$(<"$good")
printf '%s\n' "${xml/android:exported=\"false\"/android:exported=\"true\"}" >bad.xml
reject exports extra-export bad.xml "$selector" "$apk" "$dal"
write_dal "$(fingerprint <"$apk")"
reject DAL apk-hash-as-certificate "$good" "$selector" "$apk" "$dal"
write_dal "${cert//:/}"
reject DAL missing-fingerprint-separators "$good" "$selector" "$apk" "$dal"
write_dal "${cert,,}"
sign unsigned.apk false
receipt=$(gate "$good" "$selector" "$apk" "$dal")
[[ $receipt == "VERIFIED "*" schemes=v2" ]]
echo 'PASS M1-52 v2 signing profile and lowercase DAL fingerprint'
write_dal "$cert"
approve "$identity" 3005
reject version nonmonotone-code "$good" "$selector" "$apk" "$dal"
approve "${identity/3005/3006}" 3004
reject approval config-manifest-version "$good" "$selector" "$apk" "$dal"
approve "$identity" 3004
# Keep the merged XML clean while independently violating the signed payload.
cp bad.xml AndroidManifest.xml
pack
reject exports signed-extra-export "$good" "$selector" "$apk" "$dal"
cp "$good" AndroidManifest.xml
cp res/xml/file_paths.xml paths.xml
printf '<paths><files-path name="splash" path="." /></paths>\n' >res/xml/file_paths.xml
pack
reject splash-path signed-wide-file-provider "$good" "$selector" "$apk" "$dal"
cp paths.xml res/xml/file_paths.xml
printf '%s\n' "${values//twa-l1.invalid/other.$host}" >res/values/values.xml
pack
reject DAL signed-wrong-origin "$good" "$selector" "$apk" "$dal"
fixture "$app.other" "$host" 0.3.5
reject identity signed-package "$good" "$selector" "$apk" "$dal"
fixture "$app" "$host" 0.3.5 3006
reject identity signed-version-code "$good" "$selector" "$apk" "$dal"
fixture "$app" "$host" 0.3.6
reject identity signed-version "$good" "$selector" "$apk" "$dal"
fixture "$app" "other.$host" 0.3.5
reject identity signed-host "$good" "$selector" "$apk" "$dal"
fixture "$app.l1test" "$host" 0.3.5
reject L1-marker signed-l1test-package "$good" "$selector" "$apk" "$dal"
fixture "$app" "$host.invalid" 0.3.5
reject L1-marker signed-invalid-host "$good" "$selector" "$apk" "$dal"
fixture "$app" "$host" 0.3.5-l1
reject L1-marker signed-l1-version "$good" "$selector" "$apk" "$dal"
sign "$l1"
reject L1-marker signed-original-L1 "$good" "$selector" "$apk" "$dal"
echo 'PASS TWA release self-test'
