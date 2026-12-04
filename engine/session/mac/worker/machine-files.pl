use strict;
use warnings;
use Cwd qw(abs_path);
use Errno qw(ENOENT EEXIST EXDEV);
use Fcntl qw(:mode);
use File::Basename qw(dirname);
use File::Path qw(remove_tree);
use File::Temp qw(tempdir);

my ($action, $src, $base, $journal) = @ARGV;
my $sequence = 0;

sub entries {
    my ($dir) = @_;
    opendir(my $dh, $dir) or die "open directory $dir: $!";
    my @entries = sort grep { $_ ne '.' && $_ ne '..' } readdir($dh);
    closedir($dh) or die "close directory $dir: $!";
    return @entries;
}

sub mode_at {
    my ($path) = @_;
    my @st = lstat($path);
    return $st[2] if @st;
    return 0 if $! == ENOENT;
    die "stat $path: $!";
}

sub copy_leaf {
    my ($from, $to) = @_;
    system('/bin/cp', '-pPR', $from, $to) == 0 or die "copy $from to $to failed";
}

# Publish a complete record before changing the destination. Restoration is
# idempotent, including when the connection closes during a copy or reset.
sub record_change {
    my ($path, $mode, $directory) = @_;
    return unless length($journal);
    my $record = tempdir('pending.XXXXXXXX', DIR => $journal);
    if ($mode) {
        copy_leaf($path, "$record/original");
    }
    open(my $out, '>:raw', "$record/path") or die "create rollback record: $!";
    print {$out} $path or die "write rollback record: $!";
    close($out) or die "close rollback record: $!";
    if ($directory) {
        open(my $mark, '>', "$record/directory") or die "mark directory: $!";
        close($mark) or die "close marker: $!";
    }
    my $id = sprintf('%012d', ++$sequence);
    rename($record, "$journal/$id") or die "publish rollback record: $!";
}

sub install_item {
    my ($from, $to) = @_;
    return if rename($from, $to);
    die "install $to: $!" unless $! == EXDEV;
    my $tmp = tempdir('.dagger-copy.XXXXXXXX', DIR => dirname($to), CLEANUP => 1);
    copy_leaf($from, "$tmp/item");
    rename("$tmp/item", $to) or die "install $to: $!";
    rmdir($tmp) or die "remove temporary directory: $!";
}

sub protected_path {
    my ($path) = @_;
    my $home = $ENV{HOME};
    return $path =~ m{^/Users/Shared/\.dagger-mac-leases(?:/|$)}
        || $path =~ m{^/private/tmp/dagger-mac-[A-Z2-7]{26}(?:/|$)}
        || ($action eq 'apply' && ($path eq $src || index($path, "$src/") == 0))
        || (length($journal) && ($path eq "$home/.ssh" || index($path, "$home/.ssh/") == 0
                                || $path eq "$home/bin/dagger-mac-reset"))
        || (length($journal) && ($path eq $journal || index($path, "$journal/") == 0));
}

sub validate_new_tree {
    my ($from, $dir) = @_;
    foreach my $name (entries($from)) {
        my $path = "$dir/$name";
        die "reserved Mac path $path" if protected_path($path);
        my $item = "$from/$name";
        validate_new_tree($item, $path) if S_ISDIR(mode_at($item));
    }
}

sub overlay {
    my ($from, $dir) = @_;
    foreach my $name (entries($from)) {
        my $item = "$from/$name";
        my $path = ($dir eq '/' ? '' : $dir) . "/$name";
        die "reserved Mac path $path" if protected_path($path);
        my $src_mode = mode_at($item);
        my $dst_mode = mode_at($path);
        if (S_ISDIR($src_mode)) {
            # macOS system aliases such as /tmp and /var point to directories.
            # Resolve existing parents, and record changes under their real paths.
            if ($dst_mode) {
                -d $path or die "destination is not a directory: $path";
                my $real = abs_path($path) // die "resolve $path: $!";
                die "reserved Mac path $path" if protected_path($real);
                overlay($item, $real);
            } else {
                validate_new_tree($item, $path);
                record_change($path, 0, 1);
                # A new subtree can move as one unit. This preserves hard
                # links, extended attributes and directory metadata.
                install_item($item, $path);
            }
        } else {
            die "unsupported input at $item" unless S_ISREG($src_mode) || S_ISLNK($src_mode);
            die "cannot replace directory or special file at $path" if $dst_mode && !S_ISREG($dst_mode) && !S_ISLNK($dst_mode);
            record_change($path, $dst_mode, 0);
            install_item($item, $path);
        }
    }
}

sub restore {
    for my $id (reverse grep { /^\d{12}$/ } entries($journal)) {
        my $record = "$journal/$id";
        open(my $in, '<:raw', "$record/path") or die "open rollback record: $!";
        local $/;
        my $path = <$in>;
        close($in) or die "close rollback record: $!";
        my $parent = dirname($path);
        my $real = abs_path($parent);
        # If the leased workload replaced a parent with a symlink, never
        # follow it and overwrite a different guest path during cleanup.
        die "rollback parent changed: $parent" if defined($real) && $real ne $parent;
        if (-e "$record/directory") {
            my $errors;
            remove_tree($path, {error => \$errors});
            die "remove staged directory $path failed" if @$errors;
        } elsif (mode_at("$record/original")) {
            my $tmp = tempdir('.dagger-restore.XXXXXXXX', DIR => $parent, CLEANUP => 1);
            copy_leaf("$record/original", "$tmp/item");
            rename("$tmp/item", $path) or die "restore $path: $!";
            rmdir($tmp) or die "remove temporary directory: $!";
        } else {
            unlink($path) or $! == ENOENT or die "remove $path: $!";
        }
        # Retire atomically before cleaning record contents on lease release.
        rename($record, "$journal/done.$id") or die "retire rollback record: $!";
    }
}

if ($action eq 'restore') {
    restore();
} elsif ($action eq 'apply') {
    $base = abs_path($base) // die "resolve base: $!";
    if (length($journal)) {
        mkdir($journal, 0700) or $! == EEXIST or die "create rollback journal: $!";
        my @old = grep { /^\d{12}$/ } entries($journal);
        $sequence = 0 + $old[-1] if @old;
    }
    overlay($src, $base);
} else {
    die "unknown machine file operation";
}
